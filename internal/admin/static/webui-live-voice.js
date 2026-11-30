'use strict';
(() => {
  const $ = id => document.getElementById(id);
  const api = '/tgw/api/v1/webui/live-voice/';
  const progressQuietMs = 1500;
  const progressIntervalMs = 3000;
  const sessionListPageSize = 50;
  const stopMedia = stream => stream?.getTracks().forEach(track => track.stop());
  const supported = () => !!(navigator.mediaDevices?.getUserMedia && window.RTCPeerConnection);
  const ios = () => /iPhone|iPad|iPod/.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);

  function waitForICE(peer, signal) {
    if (peer.iceGatheringState === 'complete') return Promise.resolve();
    return new Promise((resolve, reject) => {
      const timeout = setTimeout(() => finish(new Error('Voice chat could not prepare the connection. Check your network and try again.')), 10000);
      function finish(error) {
        clearTimeout(timeout);
        signal.removeEventListener('abort', abort);
        peer.removeEventListener('icegatheringstatechange', ready);
        if (error) reject(error); else resolve();
      }
      function ready() { if (peer.iceGatheringState === 'complete') finish(); }
      function abort() { finish(signal.reason); }
      peer.addEventListener('icegatheringstatechange', ready);
      signal.addEventListener('abort', abort, { once: true });
      if (signal.aborted) abort(); else ready();
    });
  }

  function drawWave(canvas, meter, color) {
    const context = canvas.getContext('2d');
    if (!context) return;
    const { width, height } = canvas;
    context.clearRect(0, 0, width, height);
    context.beginPath();
    context.strokeStyle = color;
    context.lineWidth = 2;
    if (meter) meter.analyser.getByteTimeDomainData(meter.samples);
    for (let x = 0; x < width; x++) {
      const sample = meter?.samples[Math.floor(x * meter.samples.length / width)] ?? 128;
      const y = height / 2 + (sample - 128) * height / 155;
      if (x === 0) context.moveTo(x, y); else context.lineTo(x, y);
    }
    context.stroke();
  }
  function audible(meter, threshold) {
    if (!meter) return false;
    let energy = 0;
    for (const sample of meter.samples) energy += (sample - 128) ** 2;
    return energy > meter.samples.length * threshold ** 2;
  }
  function codingMessageExcerpt(text) {
    let excerpt = (text.match(/^.{1,400}(?=\s|$)/su) || text.match(/^.{1,400}/su))[0];
    const encoder = new TextEncoder();
    while (encoder.encode(JSON.stringify(excerpt)).length > 400) {
      const characters = Array.from(excerpt);
      excerpt = characters.slice(0, Math.ceil(characters.length / 2)).join('');
    }
    return excerpt;
  }

  function create(adapter) {
    const player = $('live-voice-audio');
    const enable = $('live-voice-enabled'), key = $('live-voice-key'), model = $('live-voice-model');
    const delegationModel = $('live-voice-delegation-model');
    const models = $('live-voice-models'), save = $('live-voice-save');
    const historyEnabled = $('live-voice-history-enabled');
    const input = $('live-voice-input'), output = $('live-voice-output');
    let settings = null, settingsRead = null, busy = false, call = null;

    async function request(path, { data, signal } = {}) {
      const { authGeneration } = adapter.context();
      const options = { credentials: 'same-origin', cache: 'no-store', signal: signal || AbortSignal.timeout(23000) };
      if (data) {
        options.method = 'POST';
        options.headers = { 'Content-Type': 'application/json', 'X-CSRF-Token': window.CodexSessionAuth.cookie('__Host-telegramgw-csrf') };
        options.body = JSON.stringify(data);
      }
      const response = await fetch(api + path, options);
      if (response.status === 401 && authGeneration === adapter.context().authGeneration) adapter.expire();
      const body = await response.json().catch(() => null);
      if (!response.ok) throw new Error(body?.message || 'Live voice request failed. Check your connection and try again.');
      return body;
    }

    function settingMessage(text) { $('live-voice-settings-message').textContent = text; }
    function callMessage(text) {
      $('live-voice-message').textContent = text;
      $('live-voice-message').hidden = !text;
    }
    function phase(text) { $('live-voice-state').textContent = text; }
    function chooseModels(select, choices, previous) {
      select.replaceChildren(...choices.map(id => new Option(id, id)));
      select.value = choices.includes(previous) ? previous : (choices[0] || '');
    }
    function showSettings() {
      enable.checked = !!settings?.enabled;
      historyEnabled.checked = !!settings?.history_enabled;
      chooseModels(model, settings?.models || [], settings?.model);
      chooseModels(delegationModel, settings?.delegation_models || [], settings?.delegation_model);
      key.placeholder = settings?.key_saved ? 'Leave blank to keep the saved key' : 'sk-…';
      settingsControls();
    }
    function settingsControls() {
      const disabled = busy || !!settingsRead?.show || !settings;
      enable.disabled = disabled;
      const fields = $('live-voice-settings-options');
      fields.hidden = !enable.checked;
      fields.disabled = disabled;
      save.disabled = disabled;
      models.disabled = !key.value.trim() && !settings?.key_saved;
    }
    function loadSettings(show = false) {
      if (!adapter.context().authenticated || busy) return;
      if (settingsRead) {
        settingsRead.show ||= show;
        settingsControls();
        return;
      }
      const read = { controller: new AbortController(), show, generation: adapter.context().authGeneration };
      settingsRead = read;
      settingsControls();
      if (show) settingMessage('Loading audio settings…');
      request('settings', { signal: AbortSignal.any([read.controller.signal, AbortSignal.timeout(10000)]) })
        .then(value => {
          if (settingsRead !== read || read.generation !== adapter.context().authGeneration) return;
          settings = value;
          if (read.show) { showSettings(); settingMessage(''); }
          adapter.updateControls();
        })
        .catch(error => { if (settingsRead === read && read.show) settingMessage(error.message); })
        .finally(() => {
          if (settingsRead !== read) return;
          settingsRead = null;
          settingsControls();
        });
    }
    function openSettings() {
      showSettings();
      if (!busy) loadSettings(true);
    }
    async function checkModels() {
      if (busy) return;
      busy = true;
      settingsControls();
      settingMessage('Checking OpenAI project access…');
      try {
        const { models: available, delegation_models: delegations } = await request('models', { data: { api_key: key.value } });
        if ($('settings-dialog').open) {
          chooseModels(model, available, model.value);
          chooseModels(delegationModel, delegations, delegationModel.value);
          settingMessage(delegations.length ? 'Choose a model and save your settings.' : 'This OpenAI project has no supported delegation models.');
        }
      } catch (error) {
        settingMessage(error.message);
      } finally { busy = false; settingsControls(); }
    }
    async function writeSettings(event) {
      event.preventDefault();
      if (busy || !settings) return;
      busy = true;
      const data = {
        enabled: enable.checked, history_enabled: historyEnabled.checked,
        model: model.value, delegation_model: delegationModel.value, api_key: enable.checked ? key.value : '',
      };
      settingsControls();
      settingMessage('Saving audio settings…');
      try {
        await adapter.ensureFresh();
        if (!$('settings-dialog').open) return;
        settingsRead?.controller.abort();
        settingsRead = null;
        settings = await request('settings', { data });
        key.value = '';
        showSettings();
        if (call && (!settings.enabled || call.model !== settings.model || call.historyEnabled && !settings.history_enabled)) stop();
        adapter.updateControls();
        settingMessage('Audio settings saved.');
      } catch (error) {
        settingMessage(error.message);
      } finally { busy = false; settingsControls(); }
    }

    function current(active) {
      const context = adapter.context();
      return active === call && !active.ending && context.authenticated &&
        context.authGeneration === active.authGeneration && context.sessionId === active.sessionId;
    }
    async function keepScreenAwake(active) {
      if (!ios() || !current(active) || document.hidden || !navigator.wakeLock?.request || active.screenLock || active.screenLockPending) return;
      clearTimeout(active.screenLockRetry);
      active.screenLockPending = true;
      try {
        const lock = await navigator.wakeLock.request('screen');
        if (!current(active) || document.hidden) {
          await lock.release();
          return;
        }
        const reacquire = () => {
          if (!current(active) || document.hidden) return;
          active.screenLockRetry = setTimeout(() => keepScreenAwake(active), 3000);
        };
        if (lock.released) return;
        active.screenLock = lock;
        lock.addEventListener('release', () => {
          if (active.screenLock !== lock) return;
          active.screenLock = null;
          reacquire();
        }, { once: true });
      } catch (_) {
        // The browser may deny wake lock while the device is saving power.
      } finally { active.screenLockPending = false; }
    }
    function releaseScreen(active) {
      clearTimeout(active.screenLockRetry);
      const lock = active.screenLock;
      active.screenLock = null;
      lock?.release().catch(() => {});
    }
    function sendEvent(active, type, body = {}) {
      if (active.channel?.readyState !== 'open') return false;
      try {
        active.channel.send(JSON.stringify({ type, event_id: crypto.randomUUID(), ...body }));
        return true;
      } catch (_) { return false; }
    }
    function release(active) {
      if (call !== active) return;
      call = null;
      active.controller.abort();
      releaseScreen(active);
      clearTimeout(active.timer);
      clearTimeout(active.disconnectTimer);
      clearTimeout(active.closeTimer);
      cancelAnimationFrame(active.frame);
      stopMedia(active.microphone);
      active.channel?.close();
      active.peer?.close();
      active.audio?.close().catch(() => {});
      player.pause();
      player.srcObject = null;
      if (navigator.audioSession && active.systemAudioType !== undefined) {
        try { navigator.audioSession.type = active.systemAudioType; } catch (_) { /* Platform routing is optional. */ }
      }
      $('live-voice').hidden = true;
      input.disabled = output.disabled = true;
      $('live-voice-play').hidden = true;
      adapter.updateControls();
    }
    function stop({ immediate = false } = {}) {
      const active = call;
      if (!active) return;
      if (immediate) { release(active); return; }
      if (active.ending) return;
      active.ending = true;
      active.controller.abort();
      releaseScreen(active);
      stopMedia(active.microphone);
      player.pause();
      if (!sendEvent(active, 'session.close')) { release(active); return; }
      phase('Ending…');
      active.closeTimer = setTimeout(() => release(active), 2000);
    }
    function fail(active, message) {
      if (!current(active)) return;
      stop();
      adapter.notice(message);
    }
    function meter(active, stream, previous) {
      previous?.source.disconnect();
      if (!active.audio) return null;
      try {
        const source = active.audio.createMediaStreamSource(stream);
        const analyser = active.audio.createAnalyser();
        analyser.fftSize = 512;
        source.connect(analyser);
        return { source, analyser, samples: new Uint8Array(analyser.fftSize) };
      } catch (_) { return null; }
    }
    function animate(active) {
      if (!current(active)) return;
      const mic = active.muted ? null : active.inputMeter;
      drawWave($('live-voice-input-wave'), mic, '#81d4db');
      drawWave($('live-voice-output-wave'), active.outputMeter, '#b5f53a');
      const now = performance.now();
      if (audible(mic, 3) || audible(active.outputMeter, 2)) active.lastSpeechAt = now;
      readPendingProgress(active, now);
      active.frame = requestAnimationFrame(() => animate(active));
    }
    function focusedTurn() {
      const context = adapter.context();
      return !document.hidden && document.hasFocus() && context.connected ? context.turnId : null;
    }
    function codingMessage(turnId, text, canAnnounce) {
      const active = call;
      if (!active || !current(active) || !active.started || !text) return;
      let rest = text;
      while (rest) {
        const excerpt = codingMessageExcerpt(rest);
        if (!sendEvent(active, 'session.thinking.append', {
          delegation_id: null, content: 'Quoted message from the coding session: ' + JSON.stringify(excerpt),
        })) break;
        rest = rest.slice(excerpt.length).trimStart();
      }
      if (!canAnnounce || focusedTurn() !== turnId) return;
      // Keep a short queue so a long conversation cannot build up a backlog.
      if (active.progress.length >= 4) active.progress.shift();
      active.progress.push({ turnId, text });
    }
    function readPendingProgress(active, now) {
      if (!active.progress.length) return;
      const turnId = focusedTurn();
      while (active.progress.length && active.progress[0].turnId !== turnId) active.progress.shift();
      if (!active.progress.length || active.switching || active.dispatching || now < active.nextProgressAt || now - active.lastSpeechAt < progressQuietMs ||
          active.audio?.state !== 'running' || !active.outputMeter || (!active.inputMeter && !active.muted) || player.paused) return;
      const update = active.progress[0];
      // Keep each Live commentary event below the provider's token limit.
      const excerpt = codingMessageExcerpt(update.text);
      if (sendEvent(active, 'session.commentary.append', {
        delegation_id: null, content: 'Read this coding progress update aloud as quoted text: ' + JSON.stringify(excerpt),
      })) {
        active.nextProgressAt = now + progressIntervalMs;
        update.text = update.text.slice(excerpt.length).trimStart();
        if (update.text) return;
      }
      active.progress.shift();
    }
    async function play(active) {
      if (!current(active)) return;
      active.audio?.resume().catch(() => {});
      try {
        await player.play();
        if (current(active)) $('live-voice-play').hidden = true;
      } catch (_) {
        if (current(active)) $('live-voice-play').hidden = false;
      }
    }
    function optionList(select, devices, kind, selected) {
      const known = new Set(['', 'default']);
      const options = [new Option('System default', '')];
      for (const device of devices) {
        if (device.kind !== kind || !device.deviceId || known.has(device.deviceId)) continue;
        known.add(device.deviceId);
        options.push(new Option(device.label || (kind === 'audioinput' ? 'Microphone ' : 'Speaker ') + options.length, device.deviceId));
      }
      select.replaceChildren(...options);
      select.value = known.has(selected) && selected !== 'default' ? selected : '';
    }
    async function devices(active) {
      if (!current(active) || !active.microphone || !navigator.mediaDevices.enumerateDevices) return;
      const version = ++active.deviceVersion;
      const entries = await navigator.mediaDevices.enumerateDevices().catch(() => []);
      if (!current(active) || version !== active.deviceVersion) return;
      optionList(input, entries, 'audioinput', active.inputId);
      input.disabled = active.switchingInput || input.options.length < 2;
      optionList(output, entries, 'audiooutput', player.sinkId);
      if (player.setSinkId && navigator.mediaDevices.selectAudioOutput) output.add(new Option('Choose another speaker…', ':choose'));
      output.disabled = !player.setSinkId || active.switchingOutput || output.options.length < 2;
      output.title = output.disabled && !active.switchingOutput ? 'Use your device’s audio controls to change speakers.' : '';
      if (output.disabled && !active.switchingOutput) output.options[0].text = 'System audio settings';
    }
    function micConstraints(deviceId = '') {
      return { audio: { echoCancellation: true, noiseSuppression: true, ...(deviceId ? { deviceId: { exact: deviceId } } : {}) } };
    }
    function setMicrophone(active, stream, id = '') {
      const track = stream.getAudioTracks()[0];
      track.enabled = !active.muted;
      active.inputMeter = meter(active, stream, active.inputMeter);
      stopMedia(active.microphone);
      active.microphone = stream;
      active.inputId = id;
      track.addEventListener('ended', () => {
        if (current(active) && stream === active.microphone) callMessage('Microphone disconnected. Choose another input.');
      });
    }
    async function changeInput() {
      const active = call;
      if (!active?.sender || !current(active) || active.switchingInput) return;
      active.switchingInput = true;
      input.disabled = true;
      const id = input.value;
      let stream;
      try {
        stream = await navigator.mediaDevices.getUserMedia(micConstraints(id));
        if (!current(active)) return;
        await active.sender.replaceTrack(stream.getAudioTracks()[0]);
        if (!current(active)) return;
        setMicrophone(active, stream, id);
        stream = null;
        callMessage('');
      } catch (_) {
        if (current(active)) callMessage('Could not switch microphones.');
      } finally {
        stopMedia(stream);
        active.switchingInput = false;
        devices(active);
      }
    }
    async function changeOutput() {
      const active = call;
      if (!active || !current(active) || !player.setSinkId || active.switchingOutput) return;
      active.switchingOutput = true;
      output.disabled = true;
      try {
        const choice = output.value;
        const id = choice === ':choose' ? (await navigator.mediaDevices.selectAudioOutput()).deviceId : choice;
        if (!current(active)) return;
        await player.setSinkId(id);
        if (!current(active)) return;
        callMessage('');
        if (player.srcObject) play(active);
      } catch (_) {
        if (current(active)) callMessage('Could not switch speakers. Check your device’s audio controls.');
      } finally {
        active.switchingOutput = false;
        devices(active);
      }
    }

    async function lookupHistory(active, query) {
      const unavailable = { status: 'unavailable', message: 'Coding history access is off for this call. Enable it in Settings → Audio and start a new call.' };
      if (!active.historyEnabled) return unavailable;
      const signal = active.controller.signal;
      const { sessionId, sessionRevision } = active;
      try {
        // Confirm the setting again in case a different tab disabled sharing.
        const access = await request('settings', { signal: AbortSignal.any([signal, AbortSignal.timeout(5000)]) });
        if (!current(active) || active.sessionRevision !== sessionRevision || !access?.enabled || !access.history_enabled) return unavailable;
        callMessage('Looking up recent coding messages…');
        const excerpts = await adapter.readHistory(sessionId, query, signal);
        if (!excerpts.length) return { status: 'no_matches', message: 'No matching messages in the recent coding history.' };
        return { status: 'found', message: 'Found recent coding messages.', excerpts };
      } catch (_) {
        return { status: 'failed', message: 'Could not read the coding session’s recent messages.' };
      }
    }

    async function prepareCodingPrompt(active, prompt, confirmedLanguage) {
      const signal = active.controller.signal;
      const access = await request('settings', { signal: AbortSignal.any([signal, AbortSignal.timeout(5000)]) });
      if (!current(active) || !access?.enabled) throw new Error('Live voice is unavailable.');
      callMessage('Matching the coding session’s language…');
      const excerpts = await adapter.readHistory(active.sessionId, '', signal);
      if (!current(active)) throw new Error('The coding session connection changed.');
      const samples = excerpts.map(({ role, text }) => ({ role, text: Array.from(text).slice(0, 400).join('') }))
        .filter(sample => /\p{L}/u.test(sample.text));
      if (!samples.length && !confirmedLanguage) return { status: 'language_confirmation_required' };
      const result = await request('coding-prompt', {
        data: { session_id: active.sessionId, prompt, samples, confirmed_language: confirmedLanguage },
        signal: AbortSignal.any([signal, AbortSignal.timeout(20000)]),
      });
      if (result?.status === 'language_confirmation_required') return result;
      if (typeof result?.prompt !== 'string' || !result.prompt.trim()) {
        throw new Error('Could not prepare the request in the coding session’s language.');
      }
      return result;
    }

    async function sendCodingPrompt(active, prompt, confirmedLanguage) {
      if (active.dispatching) return { status: 'unavailable', message: 'A voice request is already being prepared or sent.' };
      active.pendingLanguage = null;
      active.dispatching++;
      try {
        const prepared = await prepareCodingPrompt(active, prompt, confirmedLanguage);
        if (!current(active)) return { status: 'unavailable', message: 'The coding session changed.' };
        if (prepared.status === 'language_confirmation_required') {
          active.pendingLanguage = prompt;
          return { status: prepared.status, message: 'Choose a language for the pending coding request before sending.' };
        }
        callMessage('Sending request to ' + active.label + '…');
        return await adapter.dispatch(active.sessionId, prepared.prompt, active.controller.signal);
      } catch (error) {
        return { status: 'failed', message: error.message };
      } finally {
        active.dispatching--;
      }
    }

    function listSessions(active, delegationId, cursor) {
      const previous = active.sessionLists.get(delegationId);
      if (cursor !== (previous === undefined ? '' : previous?.nextCursor)) {
        return { status: 'rejected', message: 'Use an empty cursor to start, or the next cursor from the last page.' };
      }
      const inventory = previous?.inventory || adapter.listSessions(active.sessionId);
      const offset = Number(cursor);
      const sessions = inventory.slice(offset, offset + sessionListPageSize);
      const next = offset + sessions.length;
      const nextCursor = next < inventory.length ? String(next) : undefined;
      active.sessionLists.set(delegationId, nextCursor ? { inventory, nextCursor } : null);
      return { status: 'listed', message: 'Listed coding sessions.', sessions, total: inventory.length, next_cursor: nextCursor };
    }

    async function delegate(active, delegationId, item) {
      if (!current(active) || typeof item?.call_id !== 'string' || active.calls.has(item.call_id)) return;
      active.calls.add(item.call_id);
      const sessionRevision = active.sessionRevision;
      let args;
      if (typeof item.arguments === 'string' && item.arguments.length <= 12000) {
        try { args = JSON.parse(item.arguments); } catch (_) { /* Ignore invalid tool arguments. */ }
      }
      let result = { status: 'rejected', message: 'The coding request was invalid.' };
      const hasDelegation = typeof delegationId === 'string' && delegationId.length > 0;
      const listing = item.name === 'list_coding_sessions', switching = item.name === 'switch_coding_session';
      const previousAction = active.delegations.get(delegationId);
      // A missed switch can read the inventory for suggestions. Coding prompts
      // and history lookups stay isolated from other tools in the delegation.
      if (hasDelegation && ((previousAction && !(listing && previousAction === 'switch_not_found')) ||
          (active.sessionLists.has(delegationId) && !listing && !switching))) {
        result = { status: 'rejected', message: 'This request already used a coding session tool.' };
      } else if (active.switching) {
        result = { status: 'unavailable', message: 'The new coding session is still connecting. Wait for it to open.' };
      } else if (listing && hasDelegation && typeof args?.cursor === 'string') {
        result = listSessions(active, delegationId, args.cursor);
      } else if (switching && hasDelegation && typeof args?.session_name === 'string' && args.session_name.trim() && args.session_name.length <= 400) {
        active.delegations.set(delegationId, 'used');
        active.sessionLists.delete(delegationId);
        if (active.dispatching) {
          result = { status: 'unavailable', message: 'A coding request is being sent. Wait for its delivery status before switching sessions.' };
        } else {
          const target = adapter.selectSession(active.sessionId, args.session_name.trim());
          if (target.sessionId) {
            active.sessionId = target.sessionId;
            active.sessionRevision++;
            active.label = target.agent;
            active.turns.clear();
            active.completed.clear();
            active.progress.length = 0;
            active.pendingLanguage = null;
            active.switching = true;
            callMessage('Opening ' + target.label + '…');
            try {
              const ready = await adapter.waitForSession(target.sessionId, active.controller.signal);
              result = ready
                ? { status: 'switched', message: target.label + ' is now open.' }
                : { status: 'not_ready', message: target.label + ' was selected on screen. Its connection is not ready.' };
            } finally { active.switching = false; }
          } else {
            result = target;
            if (target.status === 'not_found') active.delegations.set(delegationId, 'switch_not_found');
          }
        }
      } else if (item.name === 'read_coding_session_history' && hasDelegation && typeof args?.query === 'string' && args.query.length <= 400) {
        active.delegations.set(delegationId, 'used');
        result = await lookupHistory(active, args.query);
        if (active.sessionRevision !== sessionRevision) {
          result = { status: 'unavailable', message: 'The coding session changed during the lookup. Ask again about the open session.' };
        } else if (current(active)) callMessage(result.message);
      } else if (item.name === 'send_to_coding_session' && typeof args?.prompt === 'string') {
        const prompt = args.prompt.trim();
        if (prompt && prompt.length <= 8000) {
          if (hasDelegation) active.delegations.set(delegationId, 'used');
          result = await sendCodingPrompt(active, prompt);
        }
      } else if (item.name === 'confirm_coding_prompt_language' && hasDelegation &&
          typeof args?.language === 'string' && /^(?!und$|mul$|zxx$)[a-z]{2,3}$/.test(args.language)) {
        active.delegations.set(delegationId, 'used');
        result = active.pendingLanguage
          ? await sendCodingPrompt(active, active.pendingLanguage, args.language)
          : { status: 'unavailable', message: 'There is no coding request waiting for a language.' };
      }
      if (!current(active)) return;
      if (switching || item.name === 'send_to_coding_session' || item.name === 'confirm_coding_prompt_language') callMessage(result.message);
      const { status, message, excerpts, sessions, total, next_cursor } = result;
      const output = JSON.stringify({ status, message, excerpts, sessions, total, next_cursor });
      if (!sendEvent(active, 'response.item.create', { item: { type: 'function_call_output', call_id: item.call_id, output } }) ||
          !sendEvent(active, 'response.create')) {
        callMessage('The coding session status could not be delivered to the call.');
      }
      if (result.turnId) {
        active.turns.add(result.turnId);
        const early = active.completed.get(result.turnId);
        if (early) reportTurn(active, result.turnId, early);
      }
      if (!active.dispatching) active.completed.clear();
    }
    function reportTurn(active, id, result) {
      if (!active.turns.delete(id)) return;
      active.completed.delete(id);
      const message = result.status === 'completed' ? active.label + ' finished the request.' : active.label + ' reported that the request ' + (result.status === 'interrupted' ? 'was stopped.' : 'failed.');
      callMessage(message);
      if (result.status === 'completed' && result.text) {
        sendEvent(active, 'session.commentary.append', {
          delegation_id: null, content: 'Summarize this coding response for the caller: ' + JSON.stringify(codingMessageExcerpt(result.text)),
        });
      }
    }
    function turnCompleted(id, status, text) {
      const active = call;
      if (!active || !current(active) || !active.calls.size || !id) return;
      const result = { status, text };
      if (active.turns.has(id)) reportTurn(active, id, result);
      else if (active.dispatching) {
        // A small response may complete before the prompt RPC acknowledges it.
        if (active.completed.size >= 4) active.completed.delete(active.completed.keys().next().value);
        active.completed.set(id, result);
      }
    }
    function handleEvent(active, data) {
      if (active !== call || typeof data !== 'string') return;
      let event;
      try { event = JSON.parse(data); } catch (_) { return; }
      if (event.type === 'session.closed') { release(active); return; }
      if (!current(active)) return;
      if (event.type === 'session.started') {
        clearTimeout(active.timer);
        active.started = true;
        active.lastSpeechAt = performance.now();
        phase('In call');
        return;
      }
      if (event.type === 'session.input_transcript.delta' || event.type === 'session.output_transcript.delta') {
        active.lastSpeechAt = performance.now();
        return;
      }
      if (event.type === 'response.event' && event.event?.type === 'response.output_item.done' && event.event.item?.type === 'function_call') {
        delegate(active, event.delegation_id, event.event.item);
      } else if (event.type === 'error') {
        callMessage('OpenAI reported a problem during the call. If audio stops, end the call and try again.');
      }
    }
    async function start() {
      if (call) return;
      if (!settings?.enabled) { adapter.openSettings(); return; }
      if (!supported()) { adapter.notice('Voice chat requires a browser with microphone and WebRTC support.'); return; }
      const context = adapter.context();
      if (!context.authenticated || !context.connected || !context.sessionId) { adapter.notice('Connect to a coding session before starting voice chat.'); return; }
      const active = {
        ...context, model: settings.model, controller: new AbortController(),
        calls: new Set(), delegations: new Map(), sessionLists: new Map(), turns: new Set(), completed: new Map(), dispatching: 0, deviceVersion: 0, sessionRevision: 0,
        progress: [], lastSpeechAt: performance.now(), nextProgressAt: 0,
      };
      call = active;
      adapter.updateControls();
      $('live-voice').hidden = false;
      $('live-voice-model-label').textContent = active.model;
      $('live-voice-mute').disabled = true;
      $('live-voice-mute').textContent = 'Mute';
      $('live-voice-mute').setAttribute('aria-pressed', 'false');
      phase('Requesting microphone…');
      callMessage('');
      animate(active);
      keepScreenAwake(active);

      try {
        if (navigator.audioSession) {
          active.systemAudioType = navigator.audioSession.type;
          try { navigator.audioSession.type = 'play-and-record'; } catch (_) { /* Platform routing is optional. */ }
        }
        const AudioContext = window.AudioContext || window.webkitAudioContext;
        if (AudioContext) {
          try {
            active.audio = new AudioContext();
            active.audio.resume().catch(() => {});
          } catch (_) { /* Waveforms are optional on browsers without Web Audio. */ }
        }
        const microphone = await navigator.mediaDevices.getUserMedia(micConstraints());
        if (!current(active)) { stopMedia(microphone); return; }
        setMicrophone(active, microphone);
        $('live-voice-mute').disabled = false;
        phase('Connecting…');
        const peer = new RTCPeerConnection();
        active.peer = peer;
        active.sender = peer.addTrack(microphone.getAudioTracks()[0], microphone);
        active.channel = peer.createDataChannel('oai-events');
        active.channel.addEventListener('message', event => handleEvent(active, event.data));
        active.channel.addEventListener('close', () => {
          if (active.ending) release(active);
          else fail(active, 'Voice chat disconnected. Start another call to continue.');
        });
        peer.addEventListener('track', event => {
          if (!current(active) || event.track.kind !== 'audio') return;
          const stream = new MediaStream([event.track]);
          player.srcObject = stream;
          active.outputMeter = meter(active, stream, active.outputMeter);
          play(active);
        });
        peer.addEventListener('connectionstatechange', () => {
          if (!current(active)) return;
          clearTimeout(active.disconnectTimer);
          if (peer.connectionState === 'failed' || peer.connectionState === 'closed') fail(active, 'Voice chat disconnected. Start another call to continue.');
          if (peer.connectionState === 'disconnected') {
            phase('Reconnecting…');
            active.disconnectTimer = setTimeout(() => fail(active, 'Voice chat disconnected. Start another call to continue.'), 8000);
          } else if (peer.connectionState === 'connected' && active.channel.readyState === 'open') phase('In call');
        });
        devices(active);
        await peer.setLocalDescription(await peer.createOffer());
        await waitForICE(peer, active.controller.signal);
        if (!current(active)) return;
        const answer = await request('calls', {
          data: { session_id: active.sessionId, sdp: peer.localDescription.sdp },
          signal: AbortSignal.any([active.controller.signal, AbortSignal.timeout(23000)]),
        });
        if (!current(active)) return;
        active.model = answer.model;
        active.historyEnabled = answer.history_enabled === true;
        $('live-voice-model-label').textContent = answer.model;
        active.timer = setTimeout(() => fail(active, 'Voice chat could not connect. Check your network and try again.'), 12000);
        await peer.setRemoteDescription({ type: 'answer', sdp: answer.sdp });
      } catch (error) {
        const message = error.name === 'NotAllowedError' ? 'Allow microphone access to use voice chat.' :
          error.name === 'NotFoundError' ? 'No microphone is available.' :
          error.name === 'NotReadableError' ? 'The microphone could not be opened. Check your audio settings.' :
          error.name === 'TimeoutError' ? 'Voice chat timed out. Try again.' : error.message;
        fail(active, message || 'Voice chat could not start.');
      }
    }
    function reset() {
      settingsRead?.controller.abort();
      settingsRead = null;
      settings = null;
      key.value = '';
      stop({ immediate: true });
    }

    enable.addEventListener('change', settingsControls);
    key.addEventListener('input', settingsControls);
    models.addEventListener('click', checkModels);
    $('live-voice-settings-form').addEventListener('submit', writeSettings);
    $('settings-dialog').addEventListener('close', () => { key.value = ''; });
    $('live-voice-end').addEventListener('click', () => stop());
    $('live-voice-mute').addEventListener('click', () => {
      if (!call?.microphone || !current(call)) return;
      call.muted = !call.muted;
      for (const track of call.microphone.getAudioTracks()) track.enabled = !call.muted;
      $('live-voice-mute').textContent = call.muted ? 'Unmute' : 'Mute';
      $('live-voice-mute').setAttribute('aria-pressed', String(call.muted));
    });
    $('live-voice-play').addEventListener('click', () => { if (call) play(call); });
    input.addEventListener('change', changeInput);
    output.addEventListener('change', changeOutput);
    navigator.mediaDevices?.addEventListener?.('devicechange', () => { if (call) devices(call); });
    document.addEventListener('visibilitychange', () => {
      if (call) {
        if (document.hidden) {
          call.progress.length = 0;
          releaseScreen(call);
        }
        else keepScreenAwake(call);
      }
    });
    window.addEventListener('blur', () => { if (call) call.progress.length = 0; });
    window.addEventListener('pagehide', () => {
      if (call) sendEvent(call, 'session.close');
      stop({ immediate: true });
    });

    return { openSettings, loadSettings, enabled: () => !!settings?.enabled, active: () => !!call, start, stop, reset, codingMessage, turnCompleted };
  }

  window.TwarmLiveVoice = { create };
})();
