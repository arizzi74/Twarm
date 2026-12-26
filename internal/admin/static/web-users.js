'use strict';

// The dialog owns its form and the one-use link. Dashboard refreshes must
// never replace a half-edited access list or redisplay an invitation.
window.TwarmWebUsers = function ({ $, el, button, call, sensitiveCall, sessions, sessionName, signedIn, expire }) {
  const section = $('users-section'), dialog = $('user-dialog'), form = $('user-form');
  let edit = null, busy = false, change = 0, read = 0, expiry;
  const sessionInputs = () => [...$('user-sessions').querySelectorAll('input')];

  function close() {
    change++;
    clearTimeout(expiry);
    busy = false;
    edit = null;
    $('user-url').value = '';
    $('user-link-help').textContent = $('user-copy-status').textContent = '';
    $('user-link').hidden = $('user-error').hidden = true;
    $('user-sessions').replaceChildren();
    form.reset();
    if (dialog.open) dialog.close();
  }
  function reset() {
    close();
    read++;
    $('user-list').replaceChildren();
    $('users-status').textContent = '';
    $('users-error').hidden = true;
  }
  function status(user) {
    if (user.disabled) return 'Disabled';
    if (user.enrolled) return 'Active';
    if (!user.invite_expires_at) return 'Needs invitation';
    return Date.parse(user.invite_expires_at) > Date.now() ? 'Invited' : 'Invitation expired';
  }
  function row(user, me) {
    const item = el('article', 'worker web-user'), info = el('div'), tags = el('div', 'badges');
    info.append(el('h3', '', user.name), tags);
    tags.append(el('span', 'badge', user.is_admin ? 'Administrator' : 'Regular user'));
    if (user.id === 1) tags.append(el('span', 'badge', 'Default'));
    if (user.id === me) tags.append(el('span', 'badge good', 'You'));
    tags.append(el('span', 'badge ' + (user.disabled ? 'bad' : user.enrolled ? 'good' : 'warning'), status(user)));
    if (!user.is_admin) {
      const n = user.session_ids.length;
      const access = [user.all_sessions ? 'All sessions' : n + ' selected session' + (n === 1 ? '' : 's')];
      if (user.can_create_sessions) access.push('Create sessions');
      if (user.can_use_voice) access.push('GPT Live');
      if (user.can_bind_telegram) access.push('Bind Telegram bots');
      if (user.can_view_browser) access.push(user.can_control_browser ? 'Control Interactive Browser' : 'View Interactive Browser');
      info.append(el('p', 'muted', access.join(' · ')));
    }
    item.append(info);
    if (user.id !== 1 && user.id !== me) {
      const actions = el('div', 'worker-actions');
      const editButton = button('Edit', 'secondary', () => open(user));
      editButton.setAttribute('aria-label', 'Edit ' + user.name);
      actions.append(editButton);
      if (!user.disabled && !user.enrolled) {
        actions.append(button('New invitation', 'secondary', () => {
          if (status(user) === 'Invited' && !confirm('Cancel the previous invitation and issue a new link for ' + user.name + '?')) return;
          open(user);
          return save(true);
        }));
      }
      item.append(actions);
    }
    return item;
  }
  async function refresh() {
    if (!signedIn() || !section.open || dialog.open) return;
    const ticket = ++read;
    try {
      const data = await call('/users');
      if (ticket !== read || !signedIn()) return;
      $('user-list').replaceChildren(...data.users.map(user => row(user, data.current_user_id)));
      $('users-error').hidden = true;
    } catch (error) {
      if (ticket !== read || !signedIn()) return;
      if (error.status === 401) return expire();
      $('users-error').textContent = error.message || 'Could not load users.';
      $('users-error').hidden = false;
    }
  }
  function filter() {
    const search = $('user-search').value.trim().toLowerCase();
    let matches = 0, count = 0;
    for (const input of sessionInputs()) {
      const label = input.parentElement;
      label.hidden = !label.textContent.toLowerCase().includes(search) && !input.value.includes(search);
      if (!label.hidden) matches++;
      if (input.checked) count++;
    }
    $('user-count').textContent = count + ' selected';
    $('user-no-matches').hidden = matches > 0;
    $('user-sessions').hidden = !matches;
  }
  function mode() {
    const admin = $('user-role').value === 'admin';
    $('user-admin-help').hidden = !admin;
    $('user-regular').hidden = admin;
    $('user-selection').hidden = $('user-scope').value === 'all';
  }
  function setBusy(value) {
    busy = value;
    for (const id of ['user-fields', 'user-close', 'user-cancel', 'user-save']) $(id).disabled = value;
    $('user-save').textContent = value ? 'Saving…' : edit ? 'Save changes' : 'Create invitation';
  }
  function open(user = null) {
    if (!signedIn() || busy || dialog.open) return;
    read++;
    const list = sessions().slice().sort((a, b) => (a.worker_name || '').localeCompare(b.worker_name || '') || sessionName(a).localeCompare(sessionName(b)) || a.session_id.localeCompare(b.session_id));
    const visible = new Set(list.map(session => session.session_id));
    if (user?.session_ids.some(id => !visible.has(id))) {
      $('users-error').textContent = 'This user has a new session. Refresh the dashboard and reopen the user to see all their sessions.';
      $('users-error').hidden = false;
      return;
    }
    edit = user;
    $('users-status').textContent = '';
    $('user-title').textContent = user ? 'Edit user' : 'Add user';
    $('user-name').value = user?.name || '';
    $('user-role').value = user?.is_admin ? 'admin' : 'regular';
    // Demoting an administrator starts with no implicit grants.
    const grants = user?.is_admin ? null : user;
    $('user-scope').value = grants?.all_sessions ? 'all' : 'selected';
    $('user-create').checked = !!grants?.can_create_sessions;
    $('user-voice').checked = !!grants?.can_use_voice;
    $('user-telegram').checked = !!grants?.can_bind_telegram;
    $('user-browser-view').checked = !!grants?.can_view_browser;
    $('user-browser-control').checked = !!grants?.can_control_browser;
    $('user-disabled').checked = !!user?.disabled;
    $('user-disabled-row').hidden = $('user-edit-note').hidden = !user;
    $('user-edit-note').textContent = user?.enrolled ? 'Saving signs this user out on every device and clears draft recovery and notifications. Their passkeys stay registered.' : 'Saving cancels the previous link. Choose New invitation to send a replacement.';
    const checked = new Set(grants?.session_ids);
    const names = new Map();
    for (const session of list) {
      const name = sessionName(session);
      names.set(name, (names.get(name) || 0) + 1);
    }
    $('user-sessions').replaceChildren(...list.map(session => {
      const label = el('label', 'user-choice'), input = el('input'), name = el('span', '', sessionName(session));
      input.type = 'checkbox';
      input.value = session.session_id;
      input.checked = checked.has(input.value);
      if (names.get(sessionName(session)) > 1) {
        const suffix = el('span', 'user-session-id', ' · ' + input.value.slice(0, 8));
        suffix.title = input.value;
        name.append(suffix);
      }
      name.append(el('small', '', [session.worker_name, session.runtime_name, session.cwd].filter(Boolean).join(' · ')));
      label.append(input, name);
      return label;
    }));
    form.hidden = false;
    setBusy(false);
    mode();
    filter();
    dialog.showModal();
    dialog.scrollTop = 0;
    $('user-name').focus();
  }
  function showInvitation(invite, name) {
    const deadline = Date.parse(invite.expires_at);
    if (!/^[\w-]{43}$/.test(invite.token) || !Number.isFinite(deadline)) throw new Error('Refresh Users and create a new invitation.');
    form.hidden = true;
    $('user-title').textContent = 'Invitation ready';
    $('user-link').hidden = false;
    $('user-url').value = location.origin + '/tgw/webui/admin/#invite=' + invite.token;
    $('user-link-help').textContent = 'Invite ' + name + ' to Twarm. The link expires at ' + new Date(deadline).toLocaleString() + '.';
    $('user-copy').disabled = false;
    $('user-copy').focus();
    expiry = setTimeout(() => {
      $('user-url').value = '';
      $('user-copy').disabled = true;
      $('user-copy-status').textContent = 'This link expired. Close this dialog and choose New invitation.';
    }, Math.max(0, deadline - Date.now()));
  }
  async function save(renew = false) {
    if (busy || !signedIn() || !dialog.open || form.hidden) return;
    const ticket = ++change;
    const current = () => ticket === change && signedIn() && dialog.open;
    const name = $('user-name').value.trim(), admin = $('user-role').value === 'admin';
    const all = admin || $('user-scope').value === 'all';
    const settings = { name, is_admin: admin, disabled: $('user-disabled').checked, revision: edit?.revision || 0,
      all_sessions: all, session_ids: all ? [] : sessionInputs().filter(input => input.checked).map(input => input.value),
      can_create_sessions: admin || $('user-create').checked, can_use_voice: admin || $('user-voice').checked, can_bind_telegram: admin || $('user-telegram').checked,
      can_view_browser: admin || $('user-browser-view').checked, can_control_browser: admin || $('user-browser-control').checked };
    $('user-error').hidden = true;
    setBusy(true);
    try {
      if (!name || new TextEncoder().encode(name).length > 64 || /[<>\p{Cc}]/u.test(name)) throw new Error('Enter a name of 1–64 bytes without angle brackets or control characters.');
      const path = '/users' + (edit ? '/' + edit.id : '') + (renew ? '/invite' : '');
      const result = await sensitiveCall(path, { method: edit && !renew ? 'PUT' : 'POST', body: JSON.stringify(renew ? { revision: edit.revision } : settings) }, current);
      if (!current()) return;
      if (result) showInvitation(result, name);
      else {
        close();
        $('users-status').textContent = name + (settings.disabled ? ' is disabled.' : ' settings saved.');
        await refresh();
      }
    } catch (error) {
      if (!current()) return;
      if (error.status === 401) return expire();
      $('user-error').textContent = error.message || 'Could not save this account. Refresh Users before trying again.';
      $('user-error').hidden = false;
      $('user-error').scrollIntoView({ block: 'nearest' });
    } finally { if (current()) setBusy(false); }
  }
  $('user-copy').addEventListener('click', async () => {
    const token = change;
    try {
      await navigator.clipboard.writeText($('user-url').value);
      if (token === change) $('user-copy-status').textContent = 'Link copied.';
    } catch (_) {
      if (token !== change) return;
      $('user-url').select();
      $('user-copy-status').textContent = 'Select Copy to copy the link.';
    }
  });
  function dismiss() { if (!busy) { close(); refresh(); } }
  dialog.addEventListener('cancel', event => { event.preventDefault(); dismiss(); });
  for (const id of ['user-close', 'user-cancel', 'user-done']) $(id).addEventListener('click', dismiss);
  $('user-add').addEventListener('click', () => open());
  $('user-role').addEventListener('change', mode);
  $('user-scope').addEventListener('change', mode);
  $('user-browser-control').addEventListener('change', event => { if (event.target.checked) $('user-browser-view').checked = true; });
  $('user-browser-view').addEventListener('change', event => { if (!event.target.checked) $('user-browser-control').checked = false; });
  $('user-search').addEventListener('input', filter);
  $('user-sessions').addEventListener('change', filter);
  section.addEventListener('toggle', refresh);
  form.addEventListener('submit', event => { event.preventDefault(); save(); });
  window.addEventListener('pagehide', close);
  return { refresh, reset };
};
