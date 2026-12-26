'use strict';
// This is a projection of parent-thread lifecycle items. It never opens child
// threads, reads a tool body or adds synthetic messages to the conversation.
window.TwarmSubagents = (() => {
  const { node, clean } = window.CodexFormat;
  const dock = document.getElementById('subagent-dock');
  const states = {
    running: ['●', 'Running', 'running'], completed: ['✓', 'Done', 'done'],
    failed: ['×', 'Failed', 'failed'], interrupted: ['■', 'Interrupted', 'stopped'],
    ended: ['–', 'Ended', 'ended'], interacted: ['↔', 'Contacted', 'contacted'],
  };
  const time = ms => Number.isSafeInteger(ms) && ms > 0 && ms <= 253402300799999 ? ms : undefined;
  const text = value => typeof value === 'string' ? clean(value).replace(/[\u202a-\u202e\u2066-\u2069]/g, '').replace(/\s+/g, ' ').trim() : '';
  let snapshot, pinnedTurn, pinnedRows = [], clock, announcement;

  function updates(item) {
    if (item.type === 'subAgentActivity') {
      // item/completed can deliver a start. Only a confirmed follow-up
      // wakes a finished agent. An ordinary message is also "interacted".
      const id = item.agentThreadId || item.agentPath;
      const followup = item.kind === 'interacted' && item.subagentFollowup === true;
      const status = item.kind === 'started' || followup ? 'running' : item.kind;
      if (id && ['running', 'interacted', 'interrupted', 'completed', 'failed'].includes(status)) {
        return [{ id, status, name: item.agentPath, followup }];
      }
    } else if (item.type === 'collabAgentToolCall' ||
      (item.type === 'dynamicToolCall' && item.namespace === 'claude' && ['Agent', 'Task', 'backgroundTask'].includes(item.tool))) {
      // The worker has already classified actual Claude agents. An ordinary
      // background shell or workflow is still an ordinary tool.
      if (Array.isArray(item.subagentUpdates)) return item.subagentUpdates.slice(0, 128);
    }
    return [];
  }

  function merge(group, update, item) {
    if (!update || typeof update.id !== 'string' || !update.id || update.id.length > 512 ||
      typeof update.status !== 'string' || !Object.hasOwn(states, update.status)) return;
    if (update.task && item && update.id !== item.id) group.delete(item.id);
    const id = update.id, previous = group.get(id);
    if (previous?.task && !update.task) return;
    if (previous && update.status === 'interacted') return;
    const status = update.status, running = status === 'running';
    const name = text(update.name);
    const when = item?._timeSource !== 'turn-started' ? time(item?._time) : undefined;
    const activity = item?.type === 'subAgentActivity';
    const start = time(update.startedAtMs) ?? time(item?.startedAtMs) ??
      (running || !activity && /-started$/.test(item?._timeSource) ? when : undefined);
    const end = time(update.completedAtMs) ?? time(item?.completedAtMs) ??
      (activity || /-completed$/.test(item?._timeSource) ? when : undefined);
    // History may contain a completion from *before* a resumed run. The
    // worker's current roster takes precedence until the next live marker.
    if (previous?.snapshot && item && !item._liveObserved &&
      (activity || running && previous.status !== 'running')) return;
    const restart = running && previous && previous.status !== 'running' && !update.task;
    group.set(id, {
      id, status, task: !!update.task, snapshot: !item,
      name: previous?.name && (update.task || !name) ? previous.name : name || text(id),
      start: restart ? start : previous?.start ?? start,
      end: running ? undefined : end ?? previous?.end,
      live: !!item?._liveObserved, followup: update.followup,
    });
  }

  function duration(row, now) {
    const end = row.status === 'running' ? now : row.end;
    if (!row.start || !end || end < row.start) return '';
    const seconds = Math.floor((end - row.start) / 1000);
    if (seconds < 60) return seconds + 's';
    if (seconds < 3600) return Math.floor(seconds / 60) + 'm ' + String(seconds % 60).padStart(2, '0') + 's';
    return Math.floor(seconds / 3600) + 'h ' + Math.floor(seconds % 3600 / 60) + 'm';
  }

  function disclosure() {
    const details = node('details', 'subagents'), summary = node('summary');
    const icon = node('span', 'subagent-branch');
    icon.setAttribute('aria-hidden', 'true');
    icon.append(node('i'), node('i'), node('i'));
    summary.append(icon, node('strong', '', 'Subagents'), node('span', 'subagent-new'), node('span', 'subagent-counts'));
    const list = node('ul', 'subagent-list');
    list.setAttribute('aria-label', 'Subagent status');
    details.append(summary, list);
    return details;
  }

  function populate(details, rows) {
    const counts = details.querySelector('.subagent-counts');
    counts.replaceChildren();
    for (const [status, [, , label]] of Object.entries(states)) {
      const n = rows.filter(row => row.status === status).length;
      if (!n) continue;
      const count = node('span', '', n + ' ' + label);
      count.dataset.status = status;
      counts.append(count);
    }
    // Keep every outcome visible on narrow screens. Running (or the first
    // outcome for a finished turn) always keeps its full text label.
    if (counts.childElementCount > 2) {
      for (const count of [...counts.children].slice(1)) {
        count.title = count.textContent;
        count.setAttribute('aria-label', count.title);
        count.textContent = states[count.dataset.status][0] + ' ' + count.title.split(' ')[0];
      }
    }
    const list = details.querySelector('ul'), scrollTop = list.scrollTop, now = Date.now();
    const entries = rows.map(row => {
      const entry = node('li'), name = node('span', 'subagent-name');
      name.title = row.name;
      if (row.name.startsWith('/root/')) name.append(node('span', 'subagent-prefix', '/root/'), row.name.slice(6));
      else name.textContent = row.name;
      const [symbol, label] = states[row.status];
      const status = node('span', 'subagent-status'), mark = node('span', '', symbol);
      mark.setAttribute('aria-hidden', 'true');
      status.dataset.status = row.status;
      status.append(mark, label);
      const elapsed = node('span', 'subagent-duration', duration(row, now));
      if (row.start) elapsed.title = 'Started ' + new Date(row.start).toLocaleString();
      entry.append(name, status, elapsed);
      return entry;
    });
    list.replaceChildren(...entries);
    list.scrollTop = scrollTop;
  }

  function tick() {
    const now = Date.now();
    for (const [i, elapsed] of dock.querySelectorAll('.subagent-duration').entries()) {
      if (pinnedRows[i]?.status === 'running') elapsed.textContent = duration(pinnedRows[i], now);
    }
  }

  function hide() {
    clearInterval(clock);
    clearTimeout(announcement);
    pinnedRows = [];
    pinnedTurn = null;
    dock.replaceChildren();
    dock.hidden = true;
  }

  function pin(turn, rows) {
    if (turn !== pinnedTurn) {
      hide();
      pinnedTurn = turn;
      const details = disclosure();
      const list = details.querySelector('ul');
      list.tabIndex = 0;
      details.addEventListener('toggle', () => {
        if (!dock.contains(details)) return;
        clearInterval(clock);
        if (details.open) { tick(); clock = setInterval(tick, 1000); }
      });
      details.querySelector('.subagent-counts').setAttribute('aria-live', 'polite');
      dock.append(details);
      dock.hidden = false;
    }
    // Preserve keyboard focus, expansion and roster scroll during unrelated
    // transcript renders. Only the small elapsed labels tick once per second.
    if (rows.length === pinnedRows.length && rows.every((r, i) => {
      const old = pinnedRows[i];
      return r.id === old.id && r.name === old.name && r.status === old.status && r.start === old.start && r.end === old.end;
    })) return;
    const details = dock.firstElementChild;
    const started = rows.filter(row => row.live && row.status === 'running' &&
      !pinnedRows.some(old => old.id === row.id && old.status === 'running'));
    pinnedRows = rows;
    populate(details, rows);
    const recent = details.querySelector('.subagent-new');
    if (started.length) {
      const last = started.at(-1);
      recent.dataset.agent = last.id;
      recent.textContent = (last.followup ? 'Resumed ' : 'Started ') + last.name.replace(/^\/root\//, '');
      clearTimeout(announcement);
      announcement = setTimeout(() => { recent.textContent = ''; }, 3000);
    } else if (recent.textContent && !rows.some(row => row.id === recent.dataset.agent && row.status === 'running')) {
      recent.textContent = '';
    }
  }

  function history(turn, rows) {
    const article = node('article', 'message subagent-history');
    article.dataset.itemId = 'subagents:' + turn;
    const details = disclosure();
    populate(details, rows);
    article.append(details);
    return article;
  }

  function project(items, activeTurn) {
    const groups = new Map(), markers = new Set(), anchors = new Map(), terminal = new Map();
    if (snapshot) {
      const group = new Map();
      for (const update of snapshot.agents) merge(group, update);
      if (group.size) groups.set(snapshot.turnId, group);
    }
    for (const item of items) {
      const turn = item._turn;
      if (!turn) continue;
      if (item._terminalTurnStatus) terminal.set(turn, item._terminalTurnStatus);
      const changes = updates(item);
      if (changes.length) {
        const group = groups.get(turn) || new Map();
        for (const change of changes) merge(group, change, item);
        if (group.size) {
          groups.set(turn, group);
          anchors.set(turn, item);
          // Keep the original inspectable launch tool. Pure lifecycle rows
          // and Claude's duplicate task markers are represented by the list.
          if (item.type === 'subAgentActivity' || item.tool === 'backgroundTask') markers.add(item);
        }
      } else if (groups.has(turn) && !anchors.has(turn)) anchors.set(turn, item);
    }
    const summaries = new Map();
    let pinned = false;
    for (const [turn, group] of groups) {
      const rows = [...group.values()];
      if (activeTurn === turn && !terminal.has(turn) && rows.some(row => row.status === 'running')) {
        pin(turn, rows);
        pinned = true;
      } else {
        for (const row of rows) {
          if (row.status !== 'running') continue;
          // Ending the parent alone doesn't prove a child succeeded.
          row.status = ['interrupted', 'cancelled', 'canceled', 'aborted'].includes(terminal.get(turn)) ? 'interrupted' : 'ended';
        }
        if (anchors.has(turn)) summaries.set(anchors.get(turn), history(turn, rows));
      }
    }
    if (!pinned && pinnedTurn) hide();
    if (!summaries.size && !markers.size) return items;
    const output = [];
    for (const item of items) {
      if (summaries.has(item)) output.push(summaries.get(item));
      if (!markers.has(item)) output.push(item);
    }
    return output;
  }

  return {
    project,
    reset() { hide(); snapshot = null; },
    resume(data, activeTurn) {
      snapshot = data?.turnId && data.turnId === activeTurn && Array.isArray(data.agents)
        ? { turnId: data.turnId, agents: data.agents.slice(0, 128) } : null;
    },
  };
})();
