'use strict';
(() => {
  const script = document.currentScript.dataset.viewer;
  const $ = id => document.getElementById(id);
  const el = key => $('browser-' + key);
  const states = ['default', 'installing', 'starting', 'waiting', 'running', 'error', 'unsupported'];

  // Size the noVNC host so its own scaling maps taps back to framebuffer
  // coordinates. Only the local viewer moves.
  function touchViewport(display, host, client, view, changed) {
    const listeners = new AbortController();
    const options = {capture:true, passive:false, signal:listeners.signal};
    const clamp = (v, min, max) => Math.min(max, Math.max(min, v));
    const canPan = () => client.mode === 'view' || view.pan;
    const limitZoom = (zoom, fit) => clamp(zoom, 1, Math.max(6, 1 / fit));
    let start, local = false, remoteDrag = false;
    function geometry() {
      const box = display.getBoundingClientRect(), canvas = host.querySelector('canvas');
      if (!box.width || !box.height || !canvas?.width || !canvas.height) return;
      const fit = Math.min(box.width / canvas.width, box.height / canvas.height);
      return {box, fit, w:canvas.width * fit, h:canvas.height * fit};
    }
    // Keep the point in the remote image under the moving midpoint. On an
    // axis that still fits, center the image instead of panning into empty space.
    function place(g, zoom, cx, cy) {
      const wasFit = view.zoom === 1;
      view.zoom = limitZoom(zoom, g.fit);
      const w = g.w * view.zoom, h = g.h * view.zoom;
      const dx = Math.max(0, (w - g.box.width) / 2);
      const dy = Math.max(0, (h - g.box.height) / 2);
      const x = clamp((.5 - cx) * w, -dx, dx), y = clamp((.5 - cy) * h, -dy, dy);
      view.cx = .5 - x / w;
      view.cy = .5 - y / h;
      host.style.width = dx ? w + 'px' : '';
      host.style.height = dy ? h + 'px' : '';
      host.style.transform = dx || dy ? 'translate(' + (x - dx) + 'px,' + (y - dy) + 'px)' : '';
      if (wasFit !== (view.zoom === 1)) {
        view.pan = true;
        changed();
      }
    }
    const observer = new ResizeObserver(() => {
      const g = geometry();
      if (g && view.zoom > 1) place(g, view.zoom, view.cx, view.cy);
    });
    observer.observe(display);

    function touch(event) {
      const fingers = Array.from(event.touches).filter(t => display.contains(t.target));
      if (event.type === 'touchstart' && fingers.length === event.changedTouches.length) {
        local = remoteDrag = false;
      }
      if (event.type === 'touchcancel') local = !remoteDrag;
      if (event.type === 'touchend' || event.type === 'touchcancel' || fingers.length > 2) {
        start = null;
        return;
      }
      if (!client.connected || remoteDrag || !fingers.length) return;
      const [a, b = a] = fingers, pinch = fingers.length === 2;
      if (!pinch && (view.zoom === 1 || !canPan())) return;
      const g = geometry();
      if (!g) return;
      const x = (a.clientX + b.clientX) / 2 - g.box.left - g.box.width / 2;
      const y = (a.clientY + b.clientY) / 2 - g.box.top - g.box.height / 2;
      const distance = pinch ? Math.max(1, Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY)) : 1;
      if (event.type === 'touchstart') {
        start = {x, y, distance, zoom:view.zoom, pinch,
          ax:view.cx + x / (g.w * view.zoom), ay:view.cy + y / (g.h * view.zoom)};
        return;
      }
      if (!start || start.pinch !== pinch) return;
      // Leave taps and ordinary two-finger scrolling to noVNC.
      const travel = Math.hypot(x - start.x, y - start.y);
      if (!local && (pinch ? Math.abs(distance - start.distance) < Math.max(5, travel / 2) : travel < 5)) return;
      local = true;
      event.preventDefault();
      const zoom = limitZoom(start.zoom * distance / start.distance, g.fit);
      place(g, zoom, start.ax - x / (g.w * zoom), start.ay - y / (g.h * zoom));
    }
    for (const type of ['touchstart','touchmove','touchend','touchcancel']) {
      display.addEventListener(type, touch, options);
    }
    // Let noVNC see the complete touch sequence for its timers and cleanup,
    // but consume local gestures before it converts them into Ctrl+wheel,
    // a drag or a tap. Never interrupt a button press already sent remotely.
    function gesture(event) {
      const kind = event.detail?.type;
      if (!kind || local || kind === 'pinch') {
        event.preventDefault();
        event.stopPropagation();
      } else if (kind === 'drag' || kind === 'twodrag' || kind === 'longpress') {
        remoteDrag = event.type !== 'gestureend';
      }
    }
    for (const type of ['gesturestart','gesturechange','gesturemove','gestureend']) {
      display.addEventListener(type, gesture, options);
    }
    return {
      get zoomed() { return view.zoom > 1; },
      get pan() { return view.pan; },
      togglePan() { view.pan = !view.pan; changed(); },
      toggleZoom() {
        const g = geometry();
        if (g) place(g, view.zoom > 1 ? 1 : 1 / g.fit, .5, .5);
      },
      close() { listeners.abort(); observer.disconnect(); },
    };
  }

  window.TwarmBrowser = { create({ state, api, auth, title, expire, blurEditable }) {
    const trigger = $('show-browser'), shell = $('shell'), dock = el('dock'), display = el('display');
    const settingsDialog = el('settings-dialog');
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
      previous?.viewport?.close();
      clearTimeout(previous?.timer);
      resetShortcuts(previous);
      if (previous?.rfb && !previous.disconnected) previous.rfb.disconnect();
      else previous?.transport?.close();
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
        if (mode === 'control' && status.clipboard) {
          // Keep the text channel on this exact control lease. Intercept
          // replies before noVNC sees them. Its RFB stream stays binary.
          client.transport = new WebSocket(url.href);
          client.transport.addEventListener('message', event => {
            if (typeof event.data !== 'string') return;
            event.stopImmediatePropagation();
            if (valid()) client.reply?.(event.data);
          });
        }
        const rfb = client.rfb = new RFB(host, client.transport || url.href, { shared: true });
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
          if (navigator.maxTouchPoints > 0 || matchMedia('(any-pointer:coarse)').matches) {
            t.view ||= {zoom:1, cx:.5, cy:.5, pan:true};
            client.viewport = touchViewport(display, host, client, t.view, render);
          }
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
      el('settings').hidden = !status?.preferences || !controls();
      el('settings').disabled = busy;
      if (settingsDialog.open) {
        const saved = status?.preferences?.saved_at;
        el('saved-status').textContent = saved ? 'Saved ' + new Date(saved).toLocaleString() : 'No saved login';
        el('save-state').disabled = busy || !online;
        el('clear-state').disabled = busy || !saved;
        el('settings-save').disabled = busy;
      }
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
      const zoomed = screen?.viewport?.zoomed ?? !screen?.rfb?.scaleViewport;
      el('zoom').textContent = zoomed ? 'Fit' : '1:1';
      el('zoom').title = zoomed ? 'Fit to panel' : screen?.viewport ? 'Actual size · pinch to zoom' : 'Actual size · drag to pan';
      el('pan').hidden = !live || !control || !zoomed;
      if (screen?.viewport) el('pan').setAttribute('aria-pressed', String(zoomed && screen.viewport.pan));
      el('shortcuts').hidden = !live || !control;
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
        const label = { start: 'Checking worker…', install: 'Preparing installation…', stop: 'Stopping browser…', verify: 'Waiting for sign-in…',
          configure: 'Saving browser settings…', save_state: 'Saving login…', clear_state: 'Clearing saved login…' };
        info(label[operation.action]); return;
      }
      if (confirming) {
        badge('Interactive browser');
        info('Stop this browser?', status?.preferences?.managed ? 'The browser will close. Saved login and proxy settings stay on the worker. Future agent work can start it again.' : 'The browser window and its temporary profile will close. Future browser tasks return to the agent’s usual setup.', 'Stop browser', 'stop');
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
    async function read(action, options) {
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
          body: JSON.stringify({ session_id: t.id, action, ...(options ? {options} : {}) }),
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
          if (['configure', 'save_state', 'clear_state'].includes(action)) {
            const message = data.settings_error || {configure:'Settings saved.', save_state:'Login saved on worker.', clear_state:'Saved login cleared.'}[action];
            el('settings-message').textContent = message;
            el('settings-message').dataset.error = String(!!data.settings_error);
            if (!data.settings_error && data.preferences) {
              el('managed').checked = data.preferences.managed;
              el('proxy').value = data.preferences.proxy || '';
            }
          }
          if (status.state !== 'running' || screen?.mode === 'control' && !controls()) dropScreen();
          if (status.state !== 'running') { warning = ''; delete t.view; }
          if (mayWatch(t) && !screen) watch();
          if (action === 'stop' && status.state === 'default') hide();
        }
      } catch (_) {
        if (current(t) && operation === op) issue = 'No response from the worker. Check status before trying again.';
      } finally {
        if (current(t) && operation === op) {
          operation = null;
          if (issue && settingsDialog.open) {
            el('settings-message').textContent = issue;
            el('settings-message').dataset.error = 'true';
          }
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
      if (settingsDialog.open) settingsDialog.close();
      if (cancelVerification) pendingAuth = null;
      const restore = !dock.hidden;
      dock.hidden = true;
      trigger.setAttribute('aria-expanded', 'false');
      confirming = false; expanded = false; retryCount = 0; warning = '';
      dropScreen();
      if (target) delete target.view;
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
    el('settings').addEventListener('click', () => {
      if (!current(target) || !controls() || !status?.preferences) return;
      el('managed').checked = status.preferences.managed;
      el('proxy').value = status.preferences.proxy || '';
      el('settings-message').textContent = '';
      settingsDialog.showModal();
      render();
    });
    el('settings-close').addEventListener('click', () => settingsDialog.close());
    settingsDialog.addEventListener('close', () => {
      el('proxy').value = '';
      el('settings-message').textContent = '';
    });
    el('settings-form').addEventListener('submit', event => {
      event.preventDefault();
      let proxy = el('proxy').value.trim();
      if (proxy && !proxy.includes('://')) proxy = 'socks5://' + proxy;
      const match = proxy.match(/^socks5:\/\/(?:\[[0-9a-fA-F:]+\]|[a-zA-Z0-9._-]+):(\d{1,5})$/);
      if (proxy && (!match || Number(match[1]) < 1 || Number(match[1]) > 65535)) {
        el('settings-message').textContent = 'Enter a SOCKS5 address, for example socks5://127.0.0.1:1080.';
        el('settings-message').dataset.error = 'true';
        return;
      }
      read('configure', {managed: el('managed').checked || !!proxy, proxy});
    });
    el('save-state').addEventListener('click', () => read('save_state'));
    el('clear-state').addEventListener('click', () => {
      if (window.confirm('Clear the saved login for this coding session?')) read('clear_state');
    });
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
      if (event.key === 'Escape' && !event.defaultPrevented && !display.contains(event.target) && event.target !== el('type') && !pasteDialog.open && !settingsDialog.open) hide();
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
      if (screen.viewport) return screen.viewport.toggleZoom();
      const rfb = screen.rfb;
      rfb.scaleViewport = !rfb.scaleViewport;
      rfb.clipViewport = !rfb.scaleViewport;
      rfb.dragViewport = !rfb.scaleViewport;
      el('pan').setAttribute('aria-pressed', String(rfb.dragViewport));
      render();
    });
    el('pan').addEventListener('click', () => {
      if (!inControl()) return;
      if (screen.viewport) return screen.viewport.togglePan();
      const rfb = screen.rfb;
      rfb.dragViewport = !rfb.dragViewport;
      el('pan').setAttribute('aria-pressed', String(rfb.dragViewport));
    });

    const input = el('type'), pasteDialog = el('paste-dialog'), pasteField = el('paste-text');
    let feedbackTimer, pasteTimer, ctrl = false;
    const controlling = client => client && client === screen && inControl() && controls() && mayWatch(target);
    function feedback(message = '') {
      clearTimeout(feedbackTimer);
      el('feedback').textContent = message;
      el('feedback').hidden = !message;
      if (message) feedbackTimer = setTimeout(() => feedback(), 3200);
    }
    function armCtrl(enabled) {
      ctrl = enabled;
      el('ctrl').setAttribute('aria-pressed', String(ctrl));
    }
    function closePaste() {
      clearTimeout(pasteTimer);
      pasteField.value = '';
      el('paste-send').disabled = true;
      if (pasteDialog.open) pasteDialog.close();
    }
    function resetShortcuts(client) {
      armCtrl(false);
      closePaste();
      feedback();
      client?.cancelRead?.();
      client?.reply?.('');
      el('copy').disabled = el('paste').disabled = false;
    }
    function startClipboard() {
      armCtrl(false);
      if (!controlling(screen) || screen.transferring) return;
      if (!screen.transport) {
        feedback('Update this worker to use Copy and Paste.');
        return;
      }
      screen.transferring = true;
      el('copy').disabled = el('paste').disabled = true;
      feedback();
      return screen;
    }
    function endClipboard(client) {
      client.transferring = false;
      if (client !== screen) return;
      el('copy').disabled = el('paste').disabled = false;
      if (controlling(client) && !pasteDialog.open && (document.activeElement === document.body ||
          document.activeElement === el('copy') || document.activeElement === el('paste'))) {
        client.rfb.focus({preventScroll:true});
      }
    }

    // One operation per socket. Do not retry a timed-out paste or accept
    // late replies on another controller's connection.
    function exchange(client, command) {
      return new Promise((resolve, reject) => {
        if (!controlling(client) || client.transport.readyState !== WebSocket.OPEN) return reject();
        const timer = setTimeout(() => {
          if (screen === client) client.transport.close();
          client.reply?.('');
        }, 8000);
        client.reply = result => {
          clearTimeout(timer);
          client.reply = null;
          if (!controlling(client) || !result) reject();
          else resolve(result);
        };
        try { client.transport.send(command); } catch { client.reply(''); }
      });
    }
    // Permission prompts can outlive the original field. Discard a delayed
    // read if the user interacts again or relinquishes this controller.
    const cancelRead = () => screen?.cancelRead?.();
    document.addEventListener('pointerdown', cancelRead, true);
    document.addEventListener('keydown', cancelRead, true);
    async function pasteText(text) {
      const client = startClipboard();
      if (!client) return;
      try {
        if (typeof text !== 'string') {
          try {
            const canceled = new Promise(resolve => { client.cancelRead = () => resolve(null); });
            text = await Promise.race([navigator.clipboard.readText(), canceled]);
          } catch {
            if (!controlling(client)) return;
            // Native Paste still works on devices that refuse readText().
            pasteDialog.showModal();
            pasteField.focus();
            pasteTimer = setTimeout(closePaste, 30000);
            return;
          } finally { client.cancelRead = null; }
        }
        if (!controlling(client)) return;
        if (text === null) { feedback('Paste canceled. Focus the field and try again.'); return; }
        if (!text || text.includes('\0')) { feedback('The clipboard has no usable text.'); return; }
        if (new TextEncoder().encode(text).length > 16384) { feedback('Paste up to 16 KiB of text at a time.'); return; }
        const reply = await exchange(client, 'paste\n' + text);
        if (controlling(client)) feedback(reply === 'pasted' ? 'Pasted' : 'Paste failed. Focus the remote field and try again.');
      } catch {
        if (controlling(client)) feedback('Paste interrupted. Check the remote field.');
      } finally { endClipboard(client); }
    }
    async function copyText() {
      const client = startClipboard();
      if (!client) return;
      let error = 'Cannot copy to this device. Check clipboard permissions.';
      const text = exchange(client, 'copy').then(reply => {
        if (!reply.startsWith('copied\n') || reply.length === 7) {
          error = reply === 'too-large' ? 'Select up to 16 KiB of text.' : 'Select text in the remote browser first.';
          throw new Error();
        }
        if (!controlling(client)) throw new Error();
        return reply.slice(7);
      });
      try {
        if (window.ClipboardItem && navigator.clipboard?.write) {
          // WebKit requires write() during the tap. Defer only the data
          // until the remote browser has acknowledged a fresh selection.
          const data = text.then(value => new Blob([value], {type:'text/plain'}));
          data.catch(() => {}); // The device may reject access before reading the item.
          await navigator.clipboard.write([new ClipboardItem({'text/plain':data})]);
        } else {
          const value = await text;
          if (controlling(client)) await navigator.clipboard.writeText(value);
        }
        if (controlling(client)) feedback('Copied to this device');
      } catch {
        if (controlling(client)) feedback(error);
      } finally {
        // A permission denial can precede the reply. Drain this request
        // before letting the next shortcut use the same connection.
        await text.catch(() => {});
        endClipboard(client);
      }
    }
    function nativePaste(event) {
      const text = event.clipboardData?.getData('text/plain');
      // Some password managers only allow the OS to fill a secure field.
      if (!text && event.target === pasteField) return;
      event.preventDefault();
      if (pasteDialog.open) closePaste();
      pasteText(text || '');
    }
    el('paste').addEventListener('click', () => pasteText());
    el('copy').addEventListener('click', copyText);
    pasteDialog.addEventListener('cancel', closePaste);
    el('paste-cancel').addEventListener('click', closePaste);
    pasteField.addEventListener('paste', nativePaste);
    pasteField.addEventListener('input', () => { el('paste-send').disabled = !pasteField.value; });
    el('paste-send').addEventListener('click', () => {
      const text = pasteField.value;
      closePaste();
      pasteText(text);
    });

    // Ctrl is local until the next key, so a blur or disconnect cannot
    // strand a modifier on the remote desktop.
    function keyboard() {
      if (!controlling(screen)) return;
      input.value = ' ';
      input.focus({preventScroll:true});
      el('keys').setAttribute('aria-pressed', 'true');
    }
    function sendKey(key) {
      if (!controlling(screen)) return;
      const rfb = screen.rfb;
      if (!ctrl) { rfb.sendKey(key); return; }
      armCtrl(false);
      if (key >= 65 && key <= 90) key += 32;
      if (key === 99) { copyText(); return; }
      if (key === 118) { pasteText(); return; }
      rfb.sendKey(0xffe3, 'ControlLeft', true);
      try { rfb.sendKey(key); }
      finally { rfb.sendKey(0xffe3, 'ControlLeft', false); }
    }
    el('keys').addEventListener('click', keyboard);
    el('ctrl').addEventListener('click', () => {
      if (!controlling(screen)) return;
      armCtrl(!ctrl);
      keyboard();
    });
    el('tab').addEventListener('click', () => {
      sendKey(0xff09);
      if (controlling(screen)) screen.rfb.focus({preventScroll:true});
    });
    display.addEventListener('pointerdown', () => armCtrl(false), true);
    input.addEventListener('blur', () => { input.value = ''; el('keys').setAttribute('aria-pressed', 'false'); });
    input.addEventListener('paste', nativePaste);
    // Keep shortcuts in the remote surface separate from the chat composer.
    dock.addEventListener('keydown', e => {
      if (!controlling(screen) || e.isComposing || e.altKey || e.shiftKey ||
          !(e.metaKey || e.ctrlKey) || (e.target !== input && !display.contains(e.target))) return;
      const key = e.key.toLowerCase();
      if (key !== 'v' && key !== 'c') return;
      e.preventDefault();
      e.stopPropagation();
      if (!e.repeat) key === 'v' ? pasteText() : copyText();
    }, true);
    input.addEventListener('keydown', e => {
      if (!controlling(screen) || e.isComposing) return;
      const key = { Enter: 0xff0d, Backspace: 0xff08, Tab: 0xff09, Escape: 0xff1b }[e.key];
      if (key) { e.preventDefault(); sendKey(key); }
      else if (ctrl && e.key.length === 1) { e.preventDefault(); sendKey(e.key.codePointAt(0)); }
    });
    input.addEventListener('input', e => {
      if (e.isComposing || !controlling(screen)) return;
      if (e.inputType === 'deleteContentBackward') sendKey(0xff08);
      else if (e.inputType === 'insertLineBreak' || e.inputType === 'insertParagraph') sendKey(0xff0d);
      else if (e.inputType === 'insertFromPaste') pasteText(e.data || '');
      else for (const char of (e.data || '')) {
        const value = char.codePointAt(0);
        sendKey(value <= 255 ? value : value + 0x1000000);
      }
      input.value = ' ';
    });
    return { available, canControl, open, sync, detach };
  }};
})();
