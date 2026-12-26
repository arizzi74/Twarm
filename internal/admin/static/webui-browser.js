'use strict';
(() => {
  const script = document.currentScript.dataset.viewer;
  const $ = id => document.getElementById(id);
  const el = key => $('browser-' + key);
  const states = ['default', 'installing', 'starting', 'waiting', 'running', 'error', 'unsupported'];

  window.TwarmBrowser = { create({ state, api, auth, title, expire, blurEditable }) {
    const trigger = $('show-browser'), shell = $('shell'), dock = el('dock'), display = el('display');
    const split = matchMedia('(min-width:1200px)');
    let target, screen, operation, status, poll, retry, issue = '', warning = '';
    let expanded = false, confirming = false, verifying = false, retryCount = 0, pendingAuth = null;
    const canControl = () => !!(state.user?.is_admin || state.user?.can_control_browser);
    const worker = () => state.workers.find(row => row.ID === state.selected?.worker_id);
    const permitted = () => canControl() || !!state.user?.can_view_browser;
    const available = () => !!(state.authenticated && state.connected && state.selected && permitted() && worker()?.supports_interactive_browser);
    const current = t => t && t === target && t.id === state.selected?.session_id && t.generation === state.generation && available();
    const active = () => ['installing', 'starting', 'waiting', 'running'].includes(status?.state);
    const controls = () => canControl() && status?.can_control !== false;
    const inControl = () => screen?.mode === 'control' && screen.connected;

    // A view socket is disposable. Control can only be acquired by a fresh
    // click. Neither a reconnect nor returning from the background replays it.
    function dropScreen() {
      clearTimeout(retry); retry = null;
      const previous = screen;
      screen = null;
      clearTimeout(previous?.timer);
      if (previous?.rfb && !previous.disconnected) previous.rfb.disconnect();
      display.replaceChildren();
      el('type').blur(); el('type').value = '';
      el('pan').setAttribute('aria-pressed', 'false');
      el('keys').setAttribute('aria-pressed', 'false');
    }
    function mayWatch(t) {
      return current(t) && !document.hidden && !dock.hidden && !confirming && !issue && status?.state === 'running';
    }
    async function watch(mode = 'view') {
      const t = target;
      if (!mayWatch(t) || mode === 'control' && !controls()) return;
      dropScreen();
      const client = screen = { mode, connected: false };
      const valid = () => mayWatch(t) && client === screen;
      function lost() {
        if (!valid()) return;
        dropScreen();
        if (mode === 'control') {
          warning = client.connected ? 'Control ended. Reconnecting in view mode.' : 'Control unavailable. Reconnecting in view mode.';
          watch();
        } else if (++retryCount <= 3) {
          retry = setTimeout(() => { retry = null; read('status'); }, 500 * (2 ** retryCount));
        } else {
          issue = 'Cannot reach the browser screen. Check its status and reconnect.';
        }
        render();
      }
      client.timer = setTimeout(lost, 15000);
      render();
      try {
        // Only the fingerprinted local noVNC module can be used as the viewer.
        const { default: RFB } = await import(script);
        if (!valid()) return;
        const url = new URL(api + '/connect', location.href);
        url.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
        url.searchParams.set('session_id', t.id);
        url.searchParams.set('browser', mode);
        // Give each connection its own target, including during delayed teardown.
        const host = document.createElement('div');
        host.className = 'browser-canvas';
        display.replaceChildren(host);
        const rfb = client.rfb = new RFB(host, url.href, { shared: true });
        rfb.viewOnly = mode !== 'control';
        rfb.scaleViewport = true;
        rfb.background = 'transparent';
        rfb.addEventListener('disconnect', () => { client.disconnected = true; lost(); });
        rfb.addEventListener('credentialsrequired', lost);
        rfb.addEventListener('securityfailure', lost);
        rfb.addEventListener('connect', () => {
          if (!valid()) return;
          clearTimeout(client.timer);
          client.connected = true;
          retryCount = 0;
          render();
          if (mode === 'control') rfb.focus({ preventScroll: true });
          else if (status.human || warning) read('status');
        });
      } catch (_) { lost(); }
    }

    function render() {
      if (!current(target)) return;
      const stage = status?.state, busy = !!operation && operation.action !== 'status';
      const online = stage === 'running', control = inControl(), live = screen?.connected && online && !confirming && !issue;
      if (active()) trigger.dataset.active = online ? 'running' : 'waiting';
      else delete trigger.dataset.active;
      trigger.title = online ? 'Interactive browser running' : 'Interactive browser';
      if (dock.hidden) return;
      el('target').textContent = title(state.selected) + ' · ' + (worker()?.Name || state.selected.worker_name || '');
      display.hidden = !live;
      el('info').hidden = !!live;
      el('alert').hidden = !warning;
      el('alert').textContent = warning;
      el('stop').hidden = busy || confirming || !controls() || !['starting', 'waiting', 'running'].includes(stage);
      el('stop').textContent = online ? 'Stop' : 'Cancel';
      el('zoom').hidden = !live;
      el('zoom').textContent = screen?.rfb?.scaleViewport ? '1:1' : 'Fit';
      el('zoom').title = screen?.rfb?.scaleViewport ? 'Actual size · drag to pan' : 'Fit to panel';
      el('pan').hidden = !live || !control || screen?.rfb?.scaleViewport;
      el('keys').hidden = !live || !control;
      el('control').hidden = !live || !controls();
      el('control').textContent = control ? 'Return to agent' : 'Take control';
      el('control').disabled = !!(status?.human && !control);
      el('back').hidden = !confirming;
      const action = el('action');
      const badge = (label, state = '') => {
        el('state').textContent = label;
        el('state').dataset.state = state;
      };
      const info = (heading, details = '', button = '', command = '') => {
        el('summary').textContent = heading;
        el('message').textContent = details;
        action.hidden = !button;
        action.textContent = button;
        action.dataset.command = command;
      };
      if (busy) {
        badge('Please wait', 'busy');
        const label = { start: 'Checking worker…', install: 'Preparing installation…', stop: 'Returning to default…', verify: 'Waiting for sign-in…' };
        info(label[operation.action]); return;
      }
      if (confirming) {
        badge('Interactive browser');
        info('Stop this browser?', 'The browser window and its temporary profile will close. Future browser tasks return to the agent’s usual setup.', 'Stop browser', 'stop');
        return;
      }
      if (issue) {
        badge('Unavailable', 'error');
        info('Browser unavailable', issue, 'Check status', 'status'); return;
      }
      if (verifying) {
        badge('Administrator');
        info('Confirm your identity', 'Sign in again to authorize installation on this worker.', 'Verify and install', 'verify'); return;
      }
      if (online) {
        if (live) {
          badge(control ? 'You have control' : status.human ? 'Human control' : 'Agent control', control || status.human ? 'human' : 'live');
        } else {
          badge('Connecting', 'busy');
          info(screen?.mode === 'control' ? 'Taking control…' : retry ? 'Reconnecting screen…' : 'Connecting screen…');
        }
        return;
      }
      if (active()) {
        const heading = { installing: 'Installing on worker…', starting: 'Starting browser…', waiting: 'Waiting for a browser' };
        const position = status.position ? 'Queue position ' + status.position : 'Please wait';
        badge(position, 'busy');
        info(heading[stage], status.message || 'You can return to chat while the worker gets ready.');
        return;
      }
      if (!status) { badge('Connecting', 'busy'); info('Checking browser…'); return; }
      badge(stage === 'error' ? 'Setup failed' : 'Agent managed', stage === 'error' ? 'error' : '');
      if (stage === 'unsupported') { info('Unavailable on this worker', status.message || 'Select a worker with interactive browser support.'); return; }
      if (status.missing?.length) {
        const install = state.user.is_admin && status.can_install;
        info('Set up this worker', [status.message, 'Missing components · ' + status.missing.join(', '),
          install ? 'Setup may install system packages and download shared tools on this worker. It will then start a browser for this session.' : 'An administrator needs to install these components.'].filter(Boolean).join('\n\n'),
          install ? 'Install and start' : 'Check again', install ? 'install' : 'start');
        if (!controls()) action.hidden = true;
        return;
      }
      const explain = controls() ? 'Start a separate browser on this worker for your next prompt. Watch the agent or take control when needed. Other viewers with access to this session can see the screen.' : 'You can view this session’s browser when someone starts it.';
      info(stage === 'error' ? 'Could not start browser' : 'Agent managed', status.message || explain,
        controls() ? stage === 'error' ? 'Try again' : 'Start interactive browser' : 'Check status', controls() ? 'start' : 'status');
    }

    function schedule() {
      clearTimeout(poll);
      if (document.hidden || !target || operation || confirming || verifying || issue || retry) return;
      if (!active() && (dock.hidden || status?.missing?.length || status?.state !== 'default' || controls())) return;
      poll = setTimeout(() => read('status'), !active() || status.state === 'running' ? (dock.hidden ? 15000 : 4000) : 1500);
    }
    async function read(action) {
      if (confirming && action === 'status') return;
      const t = target;
      if (!current(t) || operation && operation.action !== 'status' || action !== 'status' && !canControl()) return;
      clearTimeout(poll); clearTimeout(retry); retry = null;
      operation?.controller.abort();
      const op = operation = {action, controller: new AbortController()};
      confirming = false; verifying = false; issue = '';
      if (action !== 'status') { dropScreen(); warning = ''; }
      render();
      try {
        const r = await fetch(api + '/browser', {
          method: 'POST', credentials: 'same-origin', cache: 'no-store',
          headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': window.CodexSessionAuth.cookie('__Host-telegramgw-csrf') },
          body: JSON.stringify({ session_id: t.id, action }),
          signal: AbortSignal.any([op.controller.signal, AbortSignal.timeout(action === 'status' ? 15000 : 60000)]),
        });
        if (!current(t) || operation !== op) return;
        if (r.status === 401) { expire(); return; }
        const data = await r.json().catch(() => null);
        if (!current(t) || operation !== op) return;
        if (action === 'install' && r.status === 403 && data?.code === 'reauthentication_required') {
          verifying = true;
        } else if (!r.ok || !states.includes(data?.state)) {
          issue = data?.message || 'The worker did not report browser status. Check the connection and try again.';
        } else {
          status = data;
          if (status.state !== 'running' || screen?.mode === 'control' && !controls()) dropScreen();
          if (status.state !== 'running') warning = '';
          if (mayWatch(t) && !screen) watch();
          if (action === 'stop' && status.state === 'default') hide();
        }
      } catch (_) {
        if (current(t) && operation === op) issue = 'No response from the worker. Check status before trying again.';
      } finally {
        if (current(t) && operation === op) {
          operation = null;
          if (issue) dropScreen();
          render(); schedule();
        }
      }
    }

    // Only the server's explicit rejection permits retry after authentication.
    // Login rotates the cookie and rebuilds the chat, potentially on a new account.
    async function verifyInstall() {
      if (!verifying || !state.user.is_admin || pendingAuth) return;
      const previous = auth().snapshot();
      const ticket = pendingAuth = {id: target.id, worker: target.worker, owner: previous?.owner_id};
      warning = '';
      const op = operation = {action: 'verify', controller: new AbortController()};
      render();
      try {
        const result = await auth().reauthenticate();
        if (pendingAuth !== ticket || !result || result.owner_id !== ticket.owner || !state.user.is_admin ||
            ticket.id !== state.selected?.session_id || ticket.worker !== state.selected?.worker_id || !state.authenticated) return;
        ticket.verified = result.session_id;
      } catch (_) {
        if (pendingAuth === ticket) warning = 'Verification cancelled. No installation was requested.';
      } finally {
        if (operation === op) { operation = null; render(); }
        if (pendingAuth === ticket && !ticket.verified) pendingAuth = null;
        sync();
      }
    }

    function layout() {
      const wide = !dock.hidden && (expanded || !split.matches);
      shell.classList.toggle('browser-split', !dock.hidden && !wide);
      shell.classList.toggle('browser-wide', wide);
      $('workspace').inert = $('sidebar').inert = wide;
      el('size').title = expanded ? 'Restore split view' : 'Expand browser';
      el('size').setAttribute('aria-label', el('size').title);
      if (!dock.hidden) {
        const divider = el('divider');
        divider.setAttribute('aria-valuemin', '400');
        divider.setAttribute('aria-valuemax', String(Math.max(400, shell.clientWidth - 730)));
        divider.setAttribute('aria-valuenow', String(dock.clientWidth));
      }
    }
    function show() {
      blurEditable();
      dock.hidden = false;
      trigger.setAttribute('aria-expanded', 'true');
      layout();
      el('hide').focus({preventScroll:true});
    }
    function open(mode = '') {
      if (!current(target)) return;
      if (dock.hidden) show();
      if (mode) { read(mode === 'interactive' ? 'start' : 'stop'); return; }
      if (!operation) read('status');
      render();
    }
    function hide(cancelVerification = true) {
      if (cancelVerification) pendingAuth = null;
      const restore = !dock.hidden;
      dock.hidden = true;
      trigger.setAttribute('aria-expanded', 'false');
      confirming = false; expanded = false; retryCount = 0; warning = '';
      dropScreen();
      if (restore) { layout(); trigger.focus({preventScroll:true}); }
      schedule();
    }
    function detach() {
      target = null;
      operation?.controller.abort(); operation = null;
      status = null; issue = ''; verifying = false;
      clearTimeout(poll);
      delete trigger.dataset.active;
      trigger.hidden = true;
      // The passkey flow detaches chat while rotating an authenticated cookie.
      hide(false);
      for (const key of ['target', 'summary', 'message', 'alert', 'state']) el(key).textContent = '';
    }
    function sync() {
      if (pendingAuth && state.selected && (pendingAuth.id !== state.selected.session_id || pendingAuth.worker !== state.selected.worker_id)) pendingAuth = null;
      if (!available()) { if (target) detach(); return; }
      if (!current(target) || target.control !== canControl() || target.worker !== state.selected.worker_id) {
        detach();
        target = {id: state.selected.session_id, generation: state.generation, worker: state.selected.worker_id, control: canControl()};
        trigger.hidden = false;
        read('status');
      }
      if (pendingAuth?.verified && !state.loading) {
        const ticket = pendingAuth;
        pendingAuth = null;
        if (state.user.is_admin && ticket.owner && auth().snapshot()?.session_id === ticket.verified && ticket.owner === auth().snapshot()?.owner_id) {
          show(); read('install');
        }
      }
    }
    function pause() { clearTimeout(poll); dropScreen(); }
    function resume() {
      if (!current(target) || document.hidden || operation || verifying || confirming) return;
      if (!dock.hidden || active()) { warning = ''; read('status'); }
    }
    trigger.addEventListener('click', () => dock.hidden ? open() : hide());
    el('hide').addEventListener('click', () => hide());
    el('size').addEventListener('click', () => { expanded = !expanded; layout(); });
    el('action').addEventListener('click', () => {
      retryCount = 0;
      const command = el('action').dataset.command;
      if (command === 'verify') verifyInstall();
      else read(command);
    });
    el('control').addEventListener('click', () => {
      if (screen?.connected) { warning = ''; watch(inControl() ? 'view' : 'control'); }
    });
    el('stop').addEventListener('click', () => {
      if (status?.state !== 'running') { read('stop'); return; }
      clearTimeout(poll);
      if (operation?.action === 'status') { operation.controller.abort(); operation = null; }
      confirming = true;
      dropScreen();
      render();
    });
    el('back').addEventListener('click', () => { confirming = false; read('status'); });
    dock.addEventListener('keydown', event => {
      if (event.key === 'Escape' && !event.defaultPrevented && !display.contains(event.target) && event.target !== el('type')) hide();
    });
    split.addEventListener('change', layout);
    window.addEventListener('pagehide', pause);
    window.addEventListener('pageshow', event => { if (event.persisted) resume(); });
    document.addEventListener('visibilitychange', () => document.hidden ? pause() : resume());

    const divider = el('divider');
    const resize = width => {
      shell.style.setProperty('--browser-width', Math.max(400, Math.min(shell.clientWidth - 730, width)) + 'px');
      layout();
    };
    divider.addEventListener('pointerdown', e => { divider.setPointerCapture(e.pointerId); divider.classList.add('moving'); });
    divider.addEventListener('pointermove', e => {
      if (divider.hasPointerCapture(e.pointerId)) resize(shell.getBoundingClientRect().right - e.clientX);
    });
    divider.addEventListener('lostpointercapture', () => divider.classList.remove('moving'));
    divider.addEventListener('keydown', e => {
      if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
        e.preventDefault(); resize(dock.clientWidth + (e.key === 'ArrowLeft' ? 32 : -32));
      }
    });
    el('zoom').addEventListener('click', () => {
      if (!screen?.connected) return;
      const rfb = screen.rfb;
      rfb.scaleViewport = !rfb.scaleViewport;
      rfb.clipViewport = !rfb.scaleViewport;
      rfb.dragViewport = !rfb.scaleViewport;
      el('pan').setAttribute('aria-pressed', String(rfb.dragViewport));
      render();
    });
    el('pan').addEventListener('click', () => {
      if (!inControl()) return;
      const rfb = screen.rfb;
      rfb.dragViewport = !rfb.dragViewport;
      el('pan').setAttribute('aria-pressed', String(rfb.dragViewport));
    });

    // A canvas cannot summon a phone keyboard. Use a short-lived text input
    // and send individual key events, with no clipboard or draft integration.
    const input = el('type');
    el('keys').addEventListener('click', () => {
      if (!inControl()) return;
      input.value = ' ';
      input.focus({preventScroll:true});
      el('keys').setAttribute('aria-pressed', 'true');
    });
    input.addEventListener('blur', () => { input.value = ''; el('keys').setAttribute('aria-pressed', 'false'); });
    input.addEventListener('paste', e => e.preventDefault());
    input.addEventListener('keydown', e => {
      if (!inControl() || e.isComposing) return;
      const key = { Enter: 0xff0d, Backspace: 0xff08, Tab: 0xff09, Escape: 0xff1b }[e.key];
      if (key) { e.preventDefault(); screen.rfb.sendKey(key); }
    });
    input.addEventListener('input', e => {
      if (e.isComposing || !inControl()) return;
      if (e.inputType === 'deleteContentBackward') screen.rfb.sendKey(0xff08);
      else if (e.inputType === 'insertLineBreak' || e.inputType === 'insertParagraph') screen.rfb.sendKey(0xff0d);
      else if (e.inputType !== 'insertFromPaste') for (const char of (e.data || '')) {
        const value = char.codePointAt(0);
        screen.rfb.sendKey(value <= 255 ? value : value + 0x1000000);
      }
      input.value = ' ';
    });
    return { available, canControl, open, sync, detach };
  }};
})();
