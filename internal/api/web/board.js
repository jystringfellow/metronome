'use strict';

const stages = ['Ready', 'Plan', 'Execute', 'Review', 'Release'];
const pageSize = 500;
const eventLimit = 300;
let recent = [];
let snapshot;
let changed = new Set();
let lastUpdated = null;
let serverOffset = 0;
let countdowns = [];
let refreshTimer;
let refreshing = false;
let retrying = false;
let favorites = new Set();
let identity = '';
let lastActivity = new Map();
let eventIndex = {runs: new Map(), planRuns: new Map(), releaseRuns: new Map(), flags: new Map()};
let pendingEvents = [];
let returnFocus;
let detailItem = '';
const search = document.getElementById('search');
const me = document.getElementById('me');
const rail = document.getElementById('rail');
const railToggle = document.getElementById('rail-toggle');
const panel = document.getElementById('detail');
const title = document.getElementById('view-title');
const minePrompt = 'Set who you are in the Me field to see your work';

function storage(action) {
  try {
    action(localStorage);
  } catch {
    document.getElementById('storage-note').hidden = false;
  }
}

function readStorage() {
  storage(store => {
    identity = store.getItem('metronome.me') || '';
    let names;
    try { names = JSON.parse(store.getItem('metronome.favorites')); } catch { names = []; }
    favorites = new Set(Array.isArray(names) ? names.filter(name => typeof name === 'string') : []);
  });
  me.value = identity;
}

function control(text, key, action, className) {
  const node = keyed(element('button', text, className), key);
  node.type = 'button';
  node.addEventListener('click', action);
  return node;
}

function star(name, surface) {
  const pressed = favorites.has(name);
  const node = control(undefined, `${surface}:star:${name}`, () => {
    if (favorites.has(name)) favorites.delete(name);
    else favorites.add(name);
    storage(store => store.setItem('metronome.favorites', JSON.stringify([...favorites])));
    render();
    if (!document.activeElement?.dataset.key) document.querySelector('#tabs [aria-current]')?.focus();
  }, 'star');
  node.setAttribute('aria-label', `Favorite ${name}`);
  node.setAttribute('aria-pressed', String(pressed));
  return node;
}

function element(tag, text, className) {
  const node = document.createElement(tag);
  if (text !== undefined) node.textContent = text;
  if (className) node.className = className;
  return node;
}

function keyed(node, key) {
  node.dataset.key = key;
  return node;
}

function link(text, href, key, className) {
  const node = keyed(element('a', text, className), key);
  node.setAttribute('href', href);
  return node;
}

function scope() {
  const params = new URLSearchParams(location.search);
  const filter = params.get('filter');
  return {workstream: params.get('workstream') || '', item: params.get('item') || '',
    label: (params.get('label') || '').trim().replace(/\s+/g, ' ').toLowerCase(),
    filter: ['favorites', 'mine'].includes(filter) ? filter : 'all'};
}

function address({workstream, item, label, filter}) {
  const params = new URLSearchParams();
  if (workstream) params.set('workstream', workstream);
  if (item) params.set('item', item);
  if (label) params.set('label', label);
  if (filter && filter !== 'all') params.set('filter', filter);
  return `?${params}`;
}

function scopeLink(text, selection, key, current = false, className) {
  const node = link(text, address(selection), key, className);
  node.dataset.scope = '';
  if (current) node.setAttribute('aria-current', 'page');
  return node;
}

function details(key, title, children) {
  const node = keyed(element('details'), key);
  node.append(keyed(element('summary', title), `${key}:summary`), ...children);
  return node;
}

function indexByID(values) {
  return new Map(values.map(value => [value.id, value]));
}

function automaticPlanApprovals(events) {
  const approvals = new Set();
  for (let index = 2; index < events.length; index++) {
    const marker = events[index], notice = events[index - 1], approval = events[index - 2];
    if (marker.type === 'plan_auto_approved' && notice.type === 'flag_raised' && approval.type === 'plan_approved' &&
        notice.data?.ask === 'verify' && marker.data?.notice_id && marker.data.notice_id === notice.data.flag_id &&
        notice.data.subject?.kind === 'item' && marker.data.item_id === notice.data.subject.id &&
        marker.data.item_id === approval.data?.item_id && marker.data.tier === approval.data.confirmed_tier) {
      approvals.add(approval.id);
    }
  }
  return approvals;
}

function lookupBoard(board, index = eventIndex) {
  const items = indexByID(board.items);
  const slices = indexByID(board.slices);
  const grouped = (values, id) => {
    const groups = new Map();
    for (const value of values) {
      const key = id(value);
      if (!groups.has(key)) groups.set(key, []);
      groups.get(key).push(value);
    }
    return groups;
  };
  const lookup = {items, slices, ...index, automaticApprovals: automaticPlanApprovals(recent),
    workstreams: new Map(board.workstreams.map(ws => [ws.name, ws])),
    itemSlices: grouped(board.slices, slice => slice.item_id),
    openRuns: new Map(board.runs.map(run => [run.slice_id, run])),
    openPlans: new Map((board.plan_runs || []).map(run => [run.item_id, run])),
    openReleases: new Map((board.release_runs || []).map(run => [run.item_id, run]))};
  lookup.itemFlags = grouped(board.flags, flag => subjectItem(flag.subject, lookup)?.id);
  return lookup;
}

function subjectItem(subject, lookup) {
  if (!subject) return undefined;
  return subject.kind === 'item' ? lookup.items.get(subject.id) : lookup.items.get(lookup.slices.get(subject.id)?.item_id);
}

function scopedBoard(board, {workstream, label, filter}, lookup, mine) {
  const items = board.items.filter(item => (!workstream || item.workstream === workstream) &&
    (!label || item.labels?.includes(label)) && (filter !== 'mine' || mine.has(item.id)));
  const itemIDs = new Set(items.map(item => item.id));
  const slices = board.slices.filter(slice => itemIDs.has(slice.item_id));
  const sliceIDs = new Set(slices.map(slice => slice.id));
  return {items, slices, runs: board.runs.filter(run => sliceIDs.has(run.slice_id)),
    planRuns: (board.plan_runs || []).filter(run => itemIDs.has(run.item_id)),
    releaseRuns: (board.release_runs || []).filter(run => itemIDs.has(run.item_id)),
    flags: board.flags.filter(flag => itemIDs.has(subjectItem(flag.subject, lookup)?.id))};
}

function mark(node, ...keys) {
  if (keys.some(key => changed.has(key))) node.classList.add('changed');
  return node;
}

function active(item) {
  return !['done', 'dropped'].includes(item.status);
}

function mineItems(lookup) {
  const names = new Set(identity.toLowerCase().split(',').map(name => name.trim()).filter(Boolean));
  const matches = name => name && names.has(name.toLowerCase());
  const result = new Set();
  if (!names.size) return result;
  for (const item of lookup.items.values()) {
    const slices = lookup.itemSlices.get(item.id) || [];
    if ([item.owner, item.assignment?.runner, item.claimed_by, item.approver, lookup.openPlans.get(item.id)?.runner_id, lookup.openReleases.get(item.id)?.runner_id].some(matches) ||
        slices.some(slice => matches(lookup.openRuns.get(slice.id)?.runner_id) || slice.approvers?.some(matches)) ||
        lookup.itemFlags.get(item.id)?.some(flag => matches(flag.owner))) result.add(item.id);
  }
  return result;
}

function finderEmpty(selection, query, surface) {
  if (selection.filter === 'mine' && !identity.split(',').some(name => name.trim())) {
    return control(minePrompt, `${surface}:set-me`, () => { setRail(true); me.focus(); });
  }
  return element('p', query ? `No workstream matches “${search.value.trim()}”` :
    selection.filter === 'favorites' ? 'No favorites yet. Star a workstream to keep it here.' :
    selection.filter === 'mine' ? 'No matching work for your identity.' : 'No workstreams', 'muted empty');
}

function finder(streams, selection, query, items, lookup) {
  const result = streams.map(({ws, activeCount, mineCount}) => {
    const row = element('div', undefined, 'finder-row');
    const name = scopeLink(ws.name, {...selection, workstream: ws.name, item: ''}, `ws:${ws.name}`, ws.name === selection.workstream, 'finder-link');
    const count = selection.filter === 'mine' ? `${mineCount} mine` : String(activeCount);
    name.append(element('span', count, 'chip'), element('span', ` · ${stages.map(stage => `${stage} ${capacity(ws, stage)}`).join(', ')}`, 'sr-only'));
    const summary = element('div', undefined, 'finder-summary');
    summary.append(name);
    const health = finderHealth(workstreamLoops(ws));
    if (health) {
      health.id = `finder-health-${ws.name}`;
      name.setAttribute('aria-describedby', health.id);
      summary.append(health);
    }
    summary.append(activityLine(ws, lookup));
    row.append(star(ws.name, 'rail'), summary);
    return row;
  });
  if (!result.length) result.push(finderEmpty(selection, query, 'rail'));
  if (query && items.length) {
    const list = element('ul', undefined, 'search-results');
    for (const item of items) {
      const row = element('li');
      row.append(scopeLink(`${item.ref} ${item.title}`, {...selection, workstream: item.workstream, item: item.id}, `search:${item.id}`));
      list.append(row);
    }
    result.push(element('h3', 'Matching items'), list);
  }
  return result;
}

function labelsView(items, selection) {
  const counts = new Map();
  for (const item of items.filter(item => !['done', 'dropped'].includes(item.status))) {
    for (const label of item.labels || []) counts.set(label, (counts.get(label) || 0) + 1);
  }
  if (!counts.size && !selection.label) return [];
  const labels = [...counts].sort(([left, count], [right, other]) => other - count || left.localeCompare(right));
  if (selection.label && !counts.has(selection.label)) labels.unshift([selection.label, 0]);
  const links = labels.map(([label, count]) => scopeLink(`${label} · ${count}`, {...selection, item: '', label}, `label:${label}`, label === selection.label));
  const result = [scopeLink('Any label', {...selection, item: '', label: ''}, 'label:', !selection.label), ...links.slice(0, 12)];
  if (links.length > 12) {
    const more = details('more-labels', `${links.length - 12} more labels`, links.slice(12));
    if (links.slice(12).some(node => node.hasAttribute('aria-current'))) more.open = true;
    result.push(more);
  }
  return result;
}

function capacity(ws, stage) {
  const key = stage.toLowerCase();
  return `${ws.usage[key]}/${ws.limits[key]}`;
}

function stageFull(ws, stage) {
  const key = stage.toLowerCase();
  return ws.usage[key] >= ws.limits[key];
}

function strip(ws) {
  const view = mark(element('div', undefined, 'strip'), `ws:${ws.name}`);
  for (const stage of stages) {
    const key = stage.toLowerCase();
    const used = ws.usage[key], limit = ws.limits[key];
    const tile = element('div', undefined, 'tile');
    tile.setAttribute('role', 'group');
    tile.setAttribute('aria-label', `${stage}: ${used} of ${limit} used`);
    if (used >= limit) tile.classList.add(used > limit ? 'over' : 'full');
    tile.append(element('strong', stage), element('span', capacity(ws, stage), 'count'));
    if (used > limit) tile.append(element('p', 'Over limit'));
    else if (limit === 0) tile.append(element('p', 'No capacity', 'muted'));
    else if (used === limit) tile.append(element('p', 'Full'));
    if (limit > 0 || used > 0) {
      const pips = element('div', undefined, 'pips');
      pips.setAttribute('aria-hidden', 'true');
      const slots = Math.min(12, limit), filled = limit ? Math.round(used / limit * slots) : 0;
      for (let slot = 0; slot < slots; slot++) {
        pips.append(element('span', '', `pip${slot < filled ? ' used' : ''}`));
      }
      if (used > limit) pips.append(element('span', '', 'pip extra'));
      tile.append(pips);
    }
    view.append(tile);
  }
  return view;
}

function itemMeta(item, key) {
  const view = element('div', undefined, 'chips');
  const tier = ['ready', 'shelved', 'planning'].includes(item.status) ? item.predicted_tier : item.confirmed_tier;
  if (item.owner) {
    const previous = item.previous_owner && item.previous_owner !== item.owner ? ` (was ${item.previous_owner})` : '';
    view.append(element('span', `Owner: ${item.owner}${previous}`, 'chip'));
  }
  if (tier) view.append(element('span', `Tier ${tier}`, 'chip'));
  if (item.assignment) view.append(element('span', `assigned to ${item.assignment.runner} by ${item.assignment.by}`, 'chip tone-info'));
  if (item.claimed_by) view.append(element('span', `claimed by ${item.claimed_by}`, 'chip'));
  for (const label of item.labels || []) view.append(scopeLink(label, {...scope(), workstream: item.workstream, item: '', label}, `${key}:label:${label}`, false, 'chip'));
  return view;
}

function statusText(status) {
  return status.replaceAll('_', ' ');
}

function validRepo(repo) {
  const match = /^([A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)\/([A-Za-z0-9._-]+)$/.exec(repo);
  return match && match[0] === repo && !['.', '..'].includes(match[2]);
}

function prView(pr, key, mergeAsk) {
  const label = `${pr.repo}#${pr.number}`;
  if (!validRepo(pr.repo) || !Number.isInteger(pr.number) || pr.number <= 0) return label;
  const origin = mergeAsk?.question?.split(' ').at(-1)?.match(/^https?:\/\/[A-Za-z0-9.:\[\]-]+\//)?.[0];
  const node = link(`#${pr.number}`, `${origin || 'https://github.com/'}${pr.repo}/pull/${pr.number}`, key, 'chip');
  node.title = label;
  node.target = '_blank';
  node.setAttribute('rel', 'noopener noreferrer');
  return node;
}

function badge(text, tone, icon = '') {
  const node = element('span', undefined, `chip tone-${tone}`);
  if (icon) {
    const symbol = element('span', icon, 'badge-icon');
    symbol.setAttribute('aria-hidden', 'true');
    node.append(symbol, ' ');
  }
  node.append(text);
  return node;
}

function prStatus(pr, key, mergeAsk) {
  const node = element('div', undefined, 'chips');
  node.append(prView(pr, key, mergeAsk), !pr.checks_recorded ? badge('Checks not recorded', 'info') :
    pr.checks_green ? badge('Checks passed', 'ok') : badge('Checks failed', 'danger', '!'));
  if (mergeAsk) node.append(badge('Ready to merge', 'ok'), element('span', `for @${mergeAsk.owner}`, 'muted'));
  return node;
}

function duration(seconds) {
  const whole = Math.max(0, Math.floor(seconds));
  return whole >= 3600 ? `${Math.floor(whole / 3600)}h ${Math.floor(whole % 3600 / 60)}m` : `${Math.floor(whole / 60)}m ${whole % 60}s`;
}

function elapsedSince(value) {
  return (Date.now() + serverOffset - Date.parse(value)) / 1000;
}

function relative(value, human = false) {
  return `${human ? loopDuration(value) : duration(elapsedSince(value))} ago`;
}

function loopDuration(value) {
  const seconds = Math.max(0, Math.floor(elapsedSince(value)));
  const [size, unit] = seconds >= 3600 ? [3600, 'hour'] : seconds >= 60 ? [60, 'minute'] : [1, 'second'];
  const count = Math.floor(seconds / size);
  return `${count} ${unit}${count === 1 ? '' : 's'}`;
}

function leaseState(run) {
  const left = (Date.parse(run.lease_until) - Date.now() - serverOffset) / 1000;
  return {left, state: left <= 0 ? 'lease-expired' : left <= Math.max(60, snapshot.lease_seconds * 0.2) ? 'lease-expiring' : ''};
}

function updateLease({node, stale, parent, run}) {
  const {left, state} = leaseState(run);
  node.textContent = left <= 0 ? `expired ${duration(-left)} ago · stale` : `${duration(Math.ceil(left))} left${state ? ' · expiring' : ''}`;
  parent.classList.toggle('lease-expired', state === 'lease-expired');
  parent.classList.toggle('lease-expiring', state === 'lease-expiring');
  stale.hidden = state !== 'lease-expired';
}

function runView(run, parent, state, full = false) {
  mark(parent, `run:${run.id}`);
  const node = element('div');
  const chips = element('div', undefined, 'chips');
  const lease = element('span');
  const chip = badge(`${state} · `, 'info');
  const stale = badge('Stale lease', 'danger', '!');
  chip.append(lease);
  chips.append(badge(`claimed by ${run.runner_id} · ${run.id}`, 'info'), chip, stale);
  const entry = {node: lease, stale, parent, run};
  updateLease(entry);
  countdowns.push(entry);
  node.append(chips);
  if (full) {
    node.append(element('p', `Started ${relative(run.started_at)}`, 'muted'));
    if (run.last_note) node.append(element('p', run.last_note));
  }
  return node;
}

function sliceInfo(slice, lookup, key, parent, full) {
  const node = element('div');
  const slots = [slice.holds_execute && 'Execute', slice.holds_review && 'Review'].filter(Boolean);
  const run = lookup.openRuns.get(slice.id);
  if (!run || full) node.append(element('p', `${statusText(slice.status)}${slots.length ? ` · holds ${slots.join(' + ')}` : ''}`, 'muted'));
  else if (slots.length) node.append(element('p', `Holds ${slots.join(' + ')}`, 'muted'));
  if (full) node.append(element('p', slice.repo, 'muted'));
  if (slice.waits_on?.length) node.append(element('p', `waits on ${slice.waits_on.map(id => `${id} (${lookup.slices.get(id)?.status || 'unknown'})`).join(', ')}`, 'warning'));
  for (const dep of slice.item_dependencies || []) {
    if (slice.waits_on_items?.includes(dep.ref)) node.append(element('p', `waits on item ${dep.ref} (${dep.status}${dep.reason ? ': ' + dep.reason : ''})`, 'warning'));
    else if (!dep.waiting && dep.reason) node.append(element('p', `not waiting on item ${dep.ref}: ${dep.reason}`, 'warning'));
  }
  if (slice.status === 'stalled') node.append(badge(`Stalled ${slice.stalled_at ? relative(slice.stalled_at) : ''}`.trim(), 'warn', '!'));
  if (slice.rework) node.append(badge(`Rework${slice.rework_reason ? `: ${statusText(slice.rework_reason)}` : ''}`, 'warn', '!'));
  if (slice.pr) node.append(prStatus(slice.pr, `${key}:pr:${slice.id}`, slice.merge_ask));
  if (slice.approvers?.length) node.append(element('p', `Approvers: ${slice.approvers.join(', ')}`, 'muted'));
  if (run) node.append(runView(run, parent, statusText(slice.status), full));
  else if (full && slice.last_run_id) node.append(element('p', `Last run: ${slice.last_run_id}`, 'muted'));
  return node;
}

function releaseOutcome(item) {
  const report = item.last_release;
  if (!report) return null;
  if (report.outcome === 'failed') return element('p', `Release failed: ${report.reason}`, 'warning');
  if (report.outcome !== 'released') return element('p', `Release run ${statusText(report.outcome)}`, 'muted');
  const note = element('p', `Released: ${report.summary}${item.release_signoff ? ` · awaiting sign-off ${item.release_signoff}` : ''}`);
  if (/^https?:\/\//i.test(report.evidence || '')) {
    const evidence = element('a', 'Evidence');
    evidence.href = report.evidence;
    evidence.target = '_blank';
    evidence.setAttribute('rel', 'noopener noreferrer');
    note.append(' · ', evidence);
  }
  return note;
}

function itemCard(item, lookup, slice) {
  const kind = slice ? 'slice' : 'item', id = slice?.id || item.id, key = `${kind}:${id}`;
  const node = mark(element('article', undefined, 'card'), key, `item:${item.id}`);
  node.id = `card-${kind}-${id}`;
  node.dataset.card = item.id;
  const heading = element('h3');
  heading.append(element('span', item.ref, 'muted'), ' ',
    scopeLink(item.title, {...scope(), workstream: item.workstream, item: item.id}, `${key}:title`, false, 'card-title'));
  node.append(heading);
  if (slice) node.append(element('p', `${slice.id} · ${slice.title}`));
  node.append(itemMeta(item, key));
  const slices = lookup.itemSlices.get(item.id) || [];
  const flags = lookup.itemFlags.get(item.id) || [];
  if (slices.length) node.append(badge(`${slices.filter(s => s.status === 'merged').length}/${slices.length} slices merged`, 'info'));
  if (flags.length) node.append(badge(`${flags.length} ${flags.length === 1 ? 'ask' : 'asks'}`, 'warn', '!'));
  if (item.dependencies?.length) node.append(element('p', `after ${item.dependencies.map(dep => `${dep.ref} (${[dep.status, dep.reason !== dep.status && dep.reason, !dep.waiting && dep.reason && 'not waited on'].filter(Boolean).join(', ')})`).join(', ')}`, item.dependencies.some(dep => dep.waiting || dep.reason) ? 'warning' : 'muted'));
  if (slice) {
    node.append(sliceInfo(slice, lookup, key, node, false));
  } else {
    node.append(element('p', statusText(item.status), 'muted'));
    if (item.status === 'planning') {
      const run = lookup.openPlans.get(item.id);
      if (run) node.append(runView(run, node, 'planning'));
      else if (item.proposal) node.append(element('p', proposalText(item)));
      else if (item.plan_resume) node.append(element('p', statusText(item.plan_resume), 'muted'));
    } else if (item.status === 'shelved' && item.shelved_reason) {
      node.append(element('p', statusText(item.shelved_reason), 'muted'));
    }
    const releaseRun = lookup.openReleases.get(item.id);
    if (releaseRun) node.append(runView(releaseRun, node, 'release'));
    const outcome = releaseOutcome(item);
    if (outcome) node.append(outcome);
    for (const part of slices) {
      if (part.pr) node.append(prStatus(part.pr, `${key}:pr:${part.id}`, part.merge_ask));
      if (lookup.openRuns.has(part.id)) node.append(runView(lookup.openRuns.get(part.id), node, statusText(part.status)));
    }
  }
  return node;
}

function cardList(cards) {
  const list = element('ul', undefined, 'card-list');
  for (const node of cards) {
    const row = element('li');
    row.append(node);
    list.append(row);
  }
  return list;
}

function activityLine(ws, lookup) {
  const line = element('p', undefined, 'last-activity muted');
  const event = lastActivity.get(ws.name);
  if (event) line.append(eventTime(event), ' · ', eventSentence(event, lookup));
  else line.append('No activity recorded');
  return line;
}

function planGateText(gate) {
  switch (gate?.approval) {
    case 'never': return 'no person approves plans';
    case 'human_from_tier': return `a person approves tier ${gate.human_from_tier} and above`;
    default: return 'a person approves every plan';
  }
}

function overview(streams, selection, lookup, mine, query) {
  const grid = element('div', undefined, 'overview');
  for (const {ws, mineCount, runs, asks} of streams) {
    const node = element('section', undefined, 'overview-card');
    node.dataset.workstream = ws.name;
    const header = element('div', undefined, 'stream-name');
    const heading = element('h2');
    heading.append(scopeLink(ws.name, {...selection, workstream: ws.name, item: ''}, `overview:${ws.name}`));
    header.append(heading, star(ws.name, 'overview'));
    node.append(header, strip(ws), element('p', `Plan gate: ${planGateText(ws.plan_gate)}`, 'muted'),
      element('p', `${ws.usage.ready} ready · ${runs} running · ${asks} ${asks === 1 ? 'ask' : 'asks'}${identity ? ` · ${mineCount} mine` : ''}`, 'muted'),
      activityLine(ws, lookup));
    grid.append(node);
  }
  const nodes = [grid.childElementCount ? grid : finderEmpty(selection, query, 'overview')];
  if (selection.filter === 'mine' && mine.length) {
    const work = element('section', undefined, 'my-work');
    work.append(element('h2', 'My work'), cardList(mine.map(item => itemCard(item, lookup))));
    nodes.unshift(work);
  }
  return nodes;
}

function workstreamLoops(ws) {
  return (snapshot.loops || []).filter(loop => !loop.workstream || loop.workstream === ws.name);
}

function loopName(loop) {
  return loop.kind === 'github_poll' ? 'GitHub polling' : loop.target ? `${loop.kind} ${loop.target}` : loop.kind;
}

function loopHealth(loop) {
  const name = loopName(loop);
  const error = loop.last_error ? `: ${loop.last_error}` : '';
  switch (loop.state) {
    case 'healthy':
      return {tone: 'ok', label: 'Healthy', sentence: `${name} ran ${relative(loop.last_run_at, true)}, ${loop.summary}`};
    case 'failing':
      return {tone: 'danger', label: 'Failing', sentence: `${name} failing for ${loopDuration(loop.failing_since)}${error}`};
    case 'stopped':
      return {tone: 'warn', label: 'Stopped', sentence: `${name} stopped ${relative(loop.stopped_at, true)}${error}`};
    default:
      return {tone: 'info', label: 'Not run yet', sentence: `${name} ${loop.running ? 'is running its first round' : 'has not run yet'}`};
  }
}

function healthDot(tone) {
  const dot = element('span', undefined, `dot dot-${tone}`);
  dot.setAttribute('aria-hidden', 'true');
  return dot;
}

function finderHealth(loops) {
  const worst = ['failing', 'stopped', 'never_run', 'healthy'].map(state => loops.find(loop => loop.state === state)).find(Boolean);
  if (!worst) return;
  const {tone, label} = loopHealth(worst);
  const name = loopName({...worst, target: ''});
  const text = worst.state === 'healthy' ? 'Loops healthy' : worst.state === 'never_run' ? label :
    `${name[0].toUpperCase()}${name.slice(1)} ${label.toLowerCase()}`;
  const node = element('p', undefined, 'finder-health');
  node.append(healthDot(tone), text);
  return node;
}

function workstreamHealth(header, loops) {
  if (!snapshot.loops?.length) return;
  if (!loops.length) {
    header.append(element('p', 'This service runs no loops for this workstream.', 'muted'));
    return;
  }
  const list = element('ul', undefined, 'loop-health');
  list.setAttribute('aria-label', 'Loop health');
  for (const loop of loops) {
    const {tone, label, sentence} = loopHealth(loop);
    const row = element('li');
    row.append(healthDot(tone), element('strong', label), ` · ${sentence}`);
    list.append(row);
  }
  header.append(list);
  if (snapshot.loops_since) {
    const since = new Date(snapshot.loops_since);
    const time = since.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'});
    const start = since.toDateString() === new Date().toDateString() ? time : `${since.toLocaleDateString()} ${time}`;
    header.append(element('p', `Loop health since ${start}, when this service started.`, 'muted'));
  }
}

const staticEmptyStage = {
  Ready: 'Nothing Ready. Items arrive from backlog sync or intake.',
  Plan: 'Nothing in Plan. metronome plan start pulls the top Ready item.',
  Execute: 'No slices running. Runners claim approved slices with metronome next or metronome run.',
  Review: 'Nothing in review. Slices enter Review after submission; green checks make the PR ready for review.',
  Release: 'Nothing releasing. Eligible items reserve a slot when all their PRs are approved and can be claimed when those PRs merge.',
};

function emptyStage(stage, loops) {
  const loop = loops.find(entry => stage === 'Ready' && entry.kind === 'intake' ||
    (stage === 'Plan' || stage === 'Execute') && entry.kind === 'dispatch' && entry.stage === stage.toLowerCase() ||
    stage === 'Review' && entry.kind === 'github_poll' && ['failing', 'stopped'].includes(entry.state));
  if (!loop) return staticEmptyStage[stage];
  const name = loopName(loop);
  if (loop.state === 'failing') {
    return `${stage} is empty because ${name} has been failing for ${loopDuration(loop.failing_since)}${loop.last_error ? `: ${loop.last_error}` : '.'}`;
  }
  const {sentence} = loopHealth(loop);
  if (loop.state === 'stopped') return `${stage} is empty because ${sentence}`;
  if (loop.state === 'healthy') {
    const join = loop.kind === 'dispatch' ? '; ' : ' and ';
    return `${stage} is empty: ${name} last ran ${relative(loop.last_run_at, true)}${join}${loop.summary}.`;
  }
  return `${stage} is empty: ${sentence}.`;
}

function stageGroups(view) {
  const ready = view.items.filter(item => item.status === 'ready')
    .sort((left, right) => Number(Boolean(right.front)) - Number(Boolean(left.front)) || left.rank - right.rank ||
      left.id.localeCompare(right.id, undefined, {numeric: true}));
  return [
    [ready, view.items.filter(item => item.status === 'shelved')],
    [view.items.filter(item => item.status === 'planning'), []],
    [view.slices.filter(slice => ['running', 'flagged', 'stalled'].includes(slice.status) || slice.status === 'queued' && slice.holds_execute),
      view.slices.filter(slice => slice.status === 'queued' && !slice.holds_execute)],
    [view.slices.filter(slice => ['submitted', 'pr_open', 'in_review', 'approved'].includes(slice.status)), []],
    [view.items.filter(item => item.holds_release), view.items.filter(item => item.status === 'awaiting_release' && !item.holds_release)],
  ];
}

function workstreamView(ws, full, view, selection, lookup) {
  const header = element('section', undefined, 'stream-header');
  const name = element('div', undefined, 'stream-name');
  name.append(title, star(ws.name, 'header'));
  header.append(name, strip(ws), element('p', `Plan gate: ${planGateText(ws.plan_gate)}`, 'muted'), element('p',
    `${full.items.filter(item => item.status === 'done').length} done · ${full.items.filter(item => item.status === 'dropped').length} dropped · ${full.slices.filter(slice => slice.status === 'merged').length} merged slices not shown`, 'muted'),
    activityLine(ws, lookup));
  const loops = workstreamLoops(ws);
  workstreamHealth(header, loops);
  const columns = element('div', undefined, 'columns');
  const totals = stageGroups(full);
  stageGroups(view).forEach(([primary, secondary], index) => {
    const stage = stages[index], heading = element('h2', `${stage} · ${capacity(ws, stage)}`);
    const column = element('section', undefined, 'column');
    heading.id = `stage-${stage.toLowerCase()}`;
    column.setAttribute('aria-labelledby', heading.id);
    column.append(heading);
    if (selection.label || selection.filter === 'mine') column.append(element('p',
      `Showing ${primary.length + secondary.length} of ${totals[index][0].length + totals[index][1].length}`, 'muted empty'));
    const cards = values => cardList(values.map(value => value.item_id
      ? itemCard(lookup.items.get(value.item_id), lookup, value) : itemCard(value, lookup)));
    const visible = stage === 'Ready' ? primary.slice(0, 20) : primary;
    column.append(visible.length ? cards(visible) : element('p', primary.length < totals[index][0].length ?
      `No matching cards in ${stage}.` : emptyStage(stage, loops), 'empty muted'));
    if (primary.length > visible.length) column.append(details(`ready:${ws.name}`, `${primary.length - visible.length} more in Ready`, [cards(primary.slice(20))]));
    if (secondary.length) {
      if (stage === 'Ready') column.append(details(`shelved:${ws.name}`, `${secondary.length} shelved`, [cards(secondary)]));
      else column.append(element('h3', stage === 'Execute' ? 'Up next (not counted)' : 'Awaiting release (not counted)', 'divider muted'), cards(secondary));
    }
    columns.append(column);
  });
  return [header, columns];
}

function attentionView(view, board, lookup, selection) {
  const list = element('ul');
  function add(item, id, text, category) {
    if (!item) return;
    const row = element('li');
    row.append(scopeLink(text, {...selection, workstream: item.workstream, item: item.id}, `attention:${category}:${id}`));
    list.append(row);
  }
  for (const flag of view.flags) {
    const item = subjectItem(flag.subject, lookup);
    const pr = flag.ask === 'merge' && lookup.slices.get(flag.subject.id)?.pr;
    const action = item?.release_signoff === flag.id ? 'sign-off' : flag.ask === 'approve' ? 'approval' : 'an answer';
    const text = pr ? `${flag.owner} · ${flag.subject.id} ready to merge ${pr.repo}#${pr.number}` :
      `${flag.owner} · ${flag.id} needs ${action}`;
    add(item, flag.id, text, 'flag');
  }
  for (const run of [...view.runs, ...view.planRuns, ...view.releaseRuns]) {
    const {state} = leaseState(run);
    if (state) add(lookup.items.get(run.item_id || lookup.slices.get(run.slice_id)?.item_id), run.id,
      `${run.id} · ${state === 'lease-expired' ? 'stale lease' : 'lease expiring soon'}`, 'lease');
  }
  for (const slice of view.slices.filter(slice => slice.status !== 'merged')) {
    if (slice.status === 'stalled' || slice.rework || slice.pr?.checks_recorded && !slice.pr.checks_green) {
      add(lookup.items.get(slice.item_id), slice.id, `${slice.id} · ${slice.status === 'stalled' ? 'stalled' : slice.rework ? 'rework' : 'checks failed'}`, 'slice');
    }
  }
  for (const [name, used] of Object.entries(board.usage.per_approver)) {
    if (used > board.limits.per_approver) {
      const row = element('li');
      row.append(link(`${name} · over reviewer cap (${used}/${board.limits.per_approver})`, '#reviewers', `attention:reviewer:${name}`));
      list.append(row);
    }
  }
  if (!list.childElementCount) return [];
  const section = element('section');
  section.append(element('h2', `Needs attention · ${list.childElementCount}`), list);
  return [section];
}

function reviewersView(board) {
  const node = element('section');
  const cap = board.limits.per_approver;
  const counts = Object.entries(board.usage.per_approver).sort(([left], [right]) => left.localeCompare(right));
  node.append(element('h2', `Per approver (cap ${cap})`), element('p', counts.length ? counts.map(([name, used]) => `${name} ${used}/${cap}${used > cap ? ' over cap' : ''}`).join(' · ') : 'No PRs in review', 'muted'));
  return node;
}

function eventPlacement(event, lookup) {
  const data = event.data || {};
  const subject = data.subject || lookup.flags.get(data.flag_id)?.subject;
  const sliceID = data.slice_id || lookup.runs.get(data.run_id) || (subject?.kind === 'slice' ? subject.id : undefined);
  const item = lookup.items.get(data.item_id) || lookup.items.get(lookup.planRuns.get(data.run_id)) || lookup.items.get(lookup.releaseRuns.get(data.run_id)) || lookup.items.get(lookup.slices.get(sliceID)?.item_id) || subjectItem(subject, lookup);
  return {workstream: data.workstream || item?.workstream || lookup.slices.get(sliceID)?.workstream, item};
}

function eventSentence(event, lookup) {
  const data = event.data || {};
  const actor = event.actor || 'Metronome';
  const item = lookup.items.get(data.item_id);
  const name = item ? `${item.ref} “${item.title}”` : data.item_id;
  const slice = data.slice_id;
  const run = data.run_id;
  const ws = data.workstream || item?.workstream;
  const flag = data.flag_id;
  let text;
  if (name) {
    switch (event.type) {
      case 'item_added': text = `${actor} added ${name}${ws ? ` to ${ws}` : ''}`; break;
      case 'item_updated': text = `${name} was updated from the source`; break;
      case 'item_owner_changed':
        text = data.owner === data.previous
          ? `the source now names ${data.owner} as owner of ${name}`
          : `${data.source ? 'the source' : actor} changed the owner of ${name} from ${data.previous} to ${data.owner}`;
        if (data.flags?.length) text += `; moved ${data.flags.length} ${data.flags.length === 1 ? 'ask' : 'asks'}`;
        break;
      case 'item_assigned': text = `${actor} assigned ${name} to runner ${data.runner}`; break;
      case 'item_unassigned': text = `${actor} unassigned ${name}`; break;
      case 'item_shelved': text = `${name} was shelved${data.reason ? `: ${data.claimed_by ? `claimed by ${data.claimed_by} in the source` : data.reason === 'missing' ? 'no longer in the source' : data.reason.replaceAll('_', ' ')}` : ''}`; break;
      case 'item_restored': text = `${name} returned to Ready`; break;
      case 'plan_started': text = `${actor} started planning ${name}`; break;
      case 'plan_claimed': text = `${data.runner_id} claimed ${name} for planning as run ${run}`; break;
      case 'plan_proposed': if (Array.isArray(data.slices) && data.approver) text = data.runner_id
        ? `${data.slices.length} slices for ${name} proposed by runner ${data.runner_id}, launched by ${actor}, under run ${run} for ${data.approver} to approve`
        : `${actor} proposed ${data.slices.length} slices for ${name}${run ? ` under run ${run}` : ''} for ${data.approver} to approve`; break;
      case 'plan_approved': if (Array.isArray(data.slice_ids) && Number.isInteger(data.confirmed_tier)) text = lookup.automaticApprovals.has(event.id) ?
        `The plan for ${name} was approved automatically by the workstream's plan gate at tier ${data.confirmed_tier}: ${data.slice_ids.join(', ')}` :
        `${actor} approved the plan for ${name} at tier ${data.confirmed_tier}: ${data.slice_ids.join(', ')}`; break;
      case 'plan_auto_approved': text = `Plan for ${name} approved automatically by the workstream's plan gate (${planGateText(data.gate)}) at tier ${data.tier}`; break;
      case 'plan_sent_back': text = `${actor} sent the plan for ${name} back to planning: “${data.reason}”`; break;
      case 'plan_dropped': text = `${actor} dropped the plan for ${name}`; break;
      case 'item_parked': text = `${name} went back to the front of Ready`; break;
      case 'item_awaits_release': text = `${name} is awaiting release`; break;
      case 'release_slot_taken': text = `${name} took a Release slot`; break;
      case 'release_claimed': text = `${data.runner_id} claimed ${name} for release as run ${run}`; break;
      case 'release_reported': text = data.outcome === 'failed' ? `Release of ${name} failed: ${data.reason}` : `${actor} reported release of ${name}: ${data.summary}`; break;
      case 'item_done': text = `${name} is done`; break;
      case 'release_done': text = `${actor} ${data.signoff ? 'signed off on' : 'completed'} release for ${name}`; break;
    }
  }
  if (slice) {
    switch (event.type) {
      case 'slice_claimed': if (run && data.runner_id) text = `${data.runner_id} claimed ${slice} as run ${run}`; break;
      case 'slice_parked': text = `${slice} was parked`; break;
      case 'pr_opened': if (data.repo && data.number) text = `${actor} recorded PR ${data.repo}#${data.number} for ${slice}`; break;
      case 'checks_completed': if (typeof data.success === 'boolean' && data.head_sha) text = `Checks ${data.success ? 'passed' : 'failed'} for ${slice} at ${data.head_sha.slice(0, 7)}`; break;
      case 'pr_ready_for_review': text = `${slice} is ready for review`; break;
      case 'rework_fixed': if (data.head_sha) text = `${slice} is back in review at ${data.head_sha.slice(0, 7)}${data.by ? `, pushed by ${data.by}` : ''}`; break;
      case 'pr_approved': if (data.by && data.head_sha) text = `${data.by} approved ${slice} at ${data.head_sha.slice(0, 7)}`; break;
      case 'approval_withdrawn': text = `Approval was withdrawn for ${slice}`; break;
      case 'pr_changes_requested': if (data.by) text = `${data.by} requested changes on ${slice}`; break;
      case 'review_rework_requested': text = `${slice} needs review rework (${data.trigger})`; break;
      case 'review_replies_submitted': text = `Review replies submitted for ${slice}`; break;
      case 'review_replies_posted': text = `Review replies posted for ${slice}`; break;
      case 'pr_merged': text = `${slice} was merged`; break;
    }
  }
  switch (event.type) {
    case 'workstream_created': if (ws) text = `${actor} created workstream ${ws}`; break;
    case 'workstream_review_set': if (ws) text = `${actor} set review triggers for ${ws}`; break;
    case 'workstream_plan_gate_set': if (ws) text = `${actor} set the plan gate for ${ws} to ${planGateText(data.gate)}`; break;
    case 'workstream_limits_set': if (ws && data.limits) text = `${actor} set ${ws} limits: ${stages.map(stage => `${stage.toLowerCase()} ${data.limits[stage.toLowerCase()]}`).join(', ')}`; break;
    case 'flag_raised': if (data.subject?.id && data.owner && data.question) text = data.ask === 'merge' ?
      `${data.subject.id} ready to merge, asked ${data.owner}` : `${actor} asked ${data.owner} to ${data.ask || 'answer'} on ${data.subject.id}: “${data.question}”`; break;
    case 'flag_resolved': if (flag && data.answer !== undefined) {
      const raised = lookup.flags.get(flag);
      text = raised?.ask === 'merge' ? `${raised.subject.id} merge ask closed: ${data.answer}` : `${actor} answered ${flag}: “${data.answer}”`;
    } break;
    case 'flag_timed_out': if (flag) text = `${flag} timed out`; break;
    case 'heartbeat': if (run) text = data.note ? `${run} checked in: ${data.note}` : `${run} renewed its lease`; break;
    case 'run_closed': if (run) {
      const reason = {flagged: 'paused for an ask', submitted: `was submitted${data.branch ? ` on branch ${data.branch}` : ''}`, released: 'was dropped', lease_expired: 'lease expired', proposed: 'proposed a plan', reported: 'reported a release outcome', superseded: 'was superseded'}[data.reason];
      if (reason) text = `${run} ${reason}`;
    } break;
    case 'publisher_advanced': if (ws && data.publisher) text = `${actor} advanced publisher ${data.publisher} in ${ws}`; break;
  }
  text = text || `${actor} recorded ${event.type.replaceAll('_', ' ')}`;
  return text.length > 140 ? `${text.slice(0, 139)}…` : text;
}

function eventTime(event) {
  const time = element('time', relative(event.at), 'muted');
  time.dateTime = event.at;
  time.title = new Date(event.at).toLocaleString();
  return time;
}

function eventRow(event, lookup, prefix = '') {
  const row = mark(element('li'), `event:${event.id}`);
  row.append(eventTime(event), ` · ${prefix}${eventSentence(event, lookup)}`);
  return row;
}

function eventsView(selection, lookup, mine) {
  const list = element('ol', undefined, 'activity');
  let unplaced = 0;
  for (const event of [...recent].reverse()) {
    const {workstream, item} = eventPlacement(event, lookup);
    if (selection.workstream && workstream && workstream !== selection.workstream) continue;
    if ((selection.workstream && !workstream) || ((selection.label || selection.filter === 'mine') && !item)) {
      unplaced++;
      continue;
    }
    if (selection.label && !(item.labels || []).includes(selection.label)) continue;
    if (selection.filter === 'mine' && !mine.has(item.id)) continue;
    if (selection.filter === 'favorites' && !selection.workstream && !favorites.has(workstream)) continue;
    if (list.childElementCount >= 30) continue;
    list.append(eventRow(event, lookup, !selection.workstream && workstream ? `${workstream} · ` : ''));
  }
  const nodes = [list.childElementCount ? list : element('p', 'No matching events', 'muted')];
  if (unplaced) nodes.push(element('p', `${unplaced} recent events could not be placed in this view`, 'muted'));
  return nodes;
}

function shellArg(value) {
  return /^[A-Za-z0-9._@/:+-]+$/.test(value) && !value.endsWith('\n') ? value : `'${value.replaceAll("'", "'\\''")}'`;
}

function proposalText(item) {
  const author = item.proposal_runner ? ` · proposed by runner ${item.proposal_runner}, launched by ${item.proposed_by}` : '';
  return `${item.proposal.length} proposed slices${author} · awaiting ${item.approver || 'approval'}`;
}

function nextStep(item, slices, flags, lookup) {
  const id = shellArg(item.id), ws = shellArg(item.workstream), runner = shellArg(item.assignment?.runner || 'NAME');
  const workstream = lookup.workstreams.get(item.workstream);
  const planRun = lookup.openPlans.get(item.id);
  const answerable = flags.find(flag => flag.id !== item.auto_approval?.notice_id && flag.ask !== 'merge' &&
    (flag.ask !== 'approve' || flag.subject.kind !== 'item'));
  if (item.holds_release && slices.every(slice => slice.status === 'merged')) {
    const manual = `metronome release-done ${id}`;
    if (item.release_signoff) return [`metronome answer ${shellArg(item.release_signoff)} "Signed off"`, `Waiting for ${item.owner} to sign off ${item.release_signoff}.`, manual];
    if (answerable) return [`metronome answer ${shellArg(answerable.id)} "ANSWER"`, `Waiting for ${answerable.owner} to answer ${answerable.id}.`, manual];
    const run = lookup.openReleases.get(item.id);
    if (run) return [manual, `Release run ${run.id} is claimed by ${run.runner_id}.`];
    return [`metronome next --stage release --runner ${runner} --item ${id}`, 'Waiting for a release runner.', manual];
  }
  if (answerable) return [`metronome answer ${shellArg(answerable.id)} "ANSWER"`, `Waiting for ${answerable.owner} to respond.`];
  const ready = slices.find(slice => slice.merge_ask && slice.pr);
  if (ready) {
    const ask = ready.merge_ask;
    return ['', `Merge ${ready.pr.repo}#${ready.pr.number}; ready since ${new Date(ask.raised_at).toLocaleString()}; ${ask.owner} is responsible.`,
      '', ready.pr, ask];
  }
  if (item.status === 'ready') {
    if (item.prs?.length) return ['', `Waiting for GitHub PR adoption: ${item.prs.join(', ')}.`];
    if (stageFull(workstream, 'Plan')) return ['', `Waiting for Plan capacity (${capacity(workstream, 'Plan')}).`];
    return [`metronome plan start --workstream ${ws} ${id}`, 'Start planning this item.',
      !item.assignment && `metronome assign ${id} --runner NAME`];
  }
  if (item.status === 'planning' && item.proposal?.length) return [`metronome plan approve ${id}`, `Plan awaiting ${item.approver || 'its approver'}.`];
  if (item.status === 'planning' && !planRun) return [`metronome next --stage plan --runner ${runner} --item ${id}`, 'Claim the item for planning.'];
  const blockedStages = new Set();
  const claimable = slices.find(slice => {
    if (!['queued', 'stalled'].includes(slice.status) || slice.waits_on?.length ||
        slice.waits_on_items?.length || lookup.openRuns.has(slice.id)) return false;
    const executeFull = !slice.holds_execute && stageFull(workstream, 'Execute');
    const reviewFull = !slice.holds_review && stageFull(workstream, 'Review');
    if (executeFull) blockedStages.add('Execute');
    if (reviewFull) blockedStages.add('Review');
    return !executeFull && !reviewFull;
  });
  if (claimable) return [`metronome next --runner ${runner} --slice ${shellArg(claimable.id)}`, 'Claim the next available slice.'];
  const submitted = slices.find(slice => slice.status === 'submitted' && !slice.pr);
  if (submitted) return [`metronome github pr-opened --slice ${shellArg(submitted.id)} --repo ${validRepo(submitted.repo) ? submitted.repo : 'OWNER/NAME'} --number N --head SHA`, 'Record the opened pull request.'];
  if (blockedStages.size) return ['', `Waiting for capacity: ${[...blockedStages].map(stage => `${stage} (${capacity(workstream, stage)})`).join(', ')}.`];
  const review = slices.find(slice => ['pr_open', 'in_review', 'approved'].includes(slice.status));
  if (review) {
    const reviewers = review.approvers?.join(', ');
    return ['', !review.pr?.checks_green ? 'Waiting on green checks.' : review.status === 'approved' ? 'Waiting for the PR to merge.' :
      `Waiting on review${reviewers ? ` by ${reviewers}` : ''}.`, '', review.pr];
  }
  if (item.status === 'awaiting_release') return ['', 'Waiting for a Release slot.'];
  const run = planRun || slices.map(slice => lookup.openRuns.get(slice.id)).find(Boolean);
  if (run) {
    const {left} = leaseState(run);
    return [`metronome board --workstream ${ws}`, left <= 0 ? `${run.runner_id}'s lease has expired.` :
      `${run.runner_id} is working on it (lease: ${duration(Math.ceil(left))} left).`];
  }
  if (!active(item) || item.status === 'shelved') return ['', `This item is ${item.status}.`];
  return ['', 'Waiting for the remaining dependencies or stage capacity.'];
}

function detailSection(heading, ...children) {
  const section = element('section', undefined, 'detail-section');
  section.append(element('h3', heading), ...children);
  return section;
}

function closePanel() {
  navigate({...scope(), item: ''});
}

function detailView(selection, lookup) {
  if (!selection.item) {
    if (panel.open) {
      panel.close();
      panel.replaceChildren();
      const links = [...document.querySelectorAll('#lanes .card-title')];
      const previous = keyedNode(returnFocus);
      (previous?.getClientRects().length ? previous :
        links.find(node => node.closest('[data-card]').dataset.card === detailItem && node.getClientRects().length) || title).focus();
      returnFocus = undefined;
      detailItem = '';
    }
    return;
  }
  const candidate = lookup.items.get(selection.item);
  const item = candidate && (!selection.workstream || candidate.workstream === selection.workstream) ? candidate : undefined;
  const close = control('Close', 'detail:close', closePanel);
  const header = element('div', undefined, 'detail-header');
  const heading = element('h2', item ? `${item.ref} ${item.title}` : `No item ${selection.item} on this board`);
  heading.id = 'detail-title';
  header.append(heading, close);
  const nodes = [header];
  if (item) {
    const slices = lookup.itemSlices.get(item.id) || [];
    const flags = lookup.itemFlags.get(item.id) || [];
    const meta = element('p', `${statusText(item.status)} · `, 'muted');
    meta.append(scopeLink(item.workstream, {...selection, workstream: item.workstream, item: ''}, 'detail:workstream'));
    nodes.push(meta, itemMeta(item, 'detail:item'));
    if (item.intent) nodes.push(detailSection('Intent', element('p', item.intent)));
    if (item.criteria?.length) {
      const criteria = element('ul');
      criteria.append(...item.criteria.map(text => element('li', text)));
      nodes.push(detailSection('Acceptance criteria', criteria));
    }
    if (item.proposal?.length) nodes.push(detailSection('Proposed plan',
      element('p', proposalText(item))));
    if (item.auto_approval) {
      const {gate, tier} = item.auto_approval;
      const approval = detailSection('Plan approval', element('p', `Approved automatically by the workstream's plan gate (${planGateText(gate)}) at tier ${tier}.`));
      if (item.status === 'executing' && slices.length && slices.every(slice => slice.status === 'queued' && !slice.last_run_id)) {
        approval.append(element('code', `metronome plan send-back ${shellArg(item.id)} --reason TEXT`));
      }
      nodes.push(approval);
    }
    const planRun = lookup.openPlans.get(item.id);
    if (planRun) {
      const planning = detailSection('Planning run');
      planning.append(runView(planRun, planning, 'planning', true));
      nodes.push(planning);
    } else if (item.last_plan_run_id) nodes.push(detailSection('Planning run', element('p', `Last run: ${item.last_plan_run_id}`)));
    if (item.release_attempts) {
      const release = detailSection('Release', element('p', `Attempts: ${item.release_attempts}`));
      const run = lookup.openReleases.get(item.id);
      if (run) release.append(runView(run, release, 'release', true));
      const outcome = releaseOutcome(item);
      if (outcome) release.append(outcome);
      nodes.push(release);
    }
    const parts = element('ul', undefined, 'detail-slices');
    for (const slice of slices) {
      const row = element('li');
      row.append(element('strong', `${slice.id} · ${slice.title}`), sliceInfo(slice, lookup, 'detail', row, true));
      parts.append(row);
    }
    nodes.push(detailSection('Slices', slices.length ? parts : element('p', 'No slices yet.', 'muted')));
    const assignment = item.assignment;
    nodes.push(detailSection('Assignment', element('p', assignment ?
      `Assigned to ${assignment.runner} by ${assignment.by} · ${new Date(assignment.at).toLocaleString()}` : 'Not assigned')));
    const asks = element('ul');
    for (const flag of flags) {
      const row = element('li');
      row.append(element('strong', `${flag.id} · ${flag.owner} · ${flag.ask} · ${flag.subject.id}`), element('p', flag.question),
        element('p', `Waiting since ${relative(flag.raised_at)}`, 'muted'));
      asks.append(row);
    }
    nodes.push(detailSection('Asks', flags.length ? asks : element('p', 'No open asks.', 'muted')));
    const historyList = element('ol', undefined, 'activity');
    for (const event of recent.slice().reverse().filter(event => eventPlacement(event, lookup).item?.id === item.id).slice(0, 50)) {
      historyList.append(eventRow(event, lookup));
    }
    const historySection = detailSection('History', historyList.childElementCount ? historyList : element('p', 'No recent events.', 'muted'));
    if (recent.length === eventLimit && Date.parse(recent[0].at) > Date.parse(item.added_at)) {
      historySection.append(element('p', 'Older events are not loaded. Run metronome events for the full log.', 'muted'));
    }
    nodes.push(historySection);
    const [command, explanation, alternative, pr, mergeAsk] = nextStep(item, slices, flags, lookup);
    const next = detailSection('Next step', element('p', explanation));
    if (pr) next.append(prView(pr, 'detail:next:pr', mergeAsk));
    if (command) {
      const pre = element('pre'), code = element('code', command), announcement = element('p', '', 'muted');
      pre.append(code);
      announcement.setAttribute('aria-live', 'polite');
      const copy = control('Copy command', 'detail:copy', async () => {
        try {
          await navigator.clipboard.writeText(command);
          announcement.textContent = 'Copied';
        } catch {
          const selection = window.getSelection(), range = document.createRange();
          range.selectNodeContents(code);
          selection.removeAllRanges();
          selection.addRange(range);
          announcement.textContent = 'Press Ctrl+C to copy';
        }
      });
      next.append(pre, copy, announcement);
      if (alternative) {
        const other = element('pre');
        other.append(element('code', alternative));
        next.append(element('p', item.holds_release ? 'Or finish the release by hand:' : 'Or assign it to a runner:'), other);
      }
    }
    nodes.push(next);
  }
  panel.replaceChildren(...nodes);
  detailItem = selection.item;
  if (!panel.open) {
    panel.showModal();
    close.focus();
  }
  document.title = `${item ? `${item.ref} ${item.title}` : selection.item} · ${instanceName}`;
}

function signatures(board) {
  const result = new Map();
  for (const [kind, values] of [['item', board.items], ['slice', board.slices], ['run', [...board.runs, ...(board.plan_runs || []), ...(board.release_runs || [])]], ['flag', board.flags], ['ws', board.workstreams]]) {
    for (const value of values) result.set(`${kind}:${value.id || value.name}`, JSON.stringify(value));
  }
  return result;
}

function changes(board, events) {
  const result = new Set();
  if (!snapshot) return result;
  const before = signatures(snapshot), after = signatures(board);
  for (const [key, value] of after) if (before.get(key) !== value) result.add(key);
  for (const key of before.keys()) if (!after.has(key)) result.add(key);
  const previousEvents = new Set(recent.map(event => event.id));
  for (const event of events) if (!previousEvents.has(event.id)) result.add(`event:${event.id}`);
  return result;
}

function render() {
  if (!snapshot) return;
  const headingFocused = document.activeElement === title;
  const focusKey = document.activeElement?.dataset.key;
  const expanded = new Map([...document.querySelectorAll('details')].map(node => [node.dataset.key, node.open]));
  const selection = scope();
  const lookup = lookupBoard(snapshot);
  const mine = mineItems(lookup);
  const query = search.value.trim().toLowerCase();
  const matches = item => `${item.ref} ${item.title}`.toLowerCase().includes(query);
  const scoped = scopedBoard(snapshot, selection, lookup, mine);
  const full = scopedBoard(snapshot, {workstream: selection.workstream}, lookup, mine);
  const counts = new Map(snapshot.workstreams.map(ws => [ws.name, {ws, activeCount: 0, mineCount: 0, runs: 0, asks: 0}]));
  for (const item of snapshot.items.filter(active)) {
    const stream = counts.get(item.workstream);
    if (!stream) continue;
    stream.activeCount++;
    if (mine.has(item.id)) stream.mineCount++;
    stream.asks += lookup.itemFlags.get(item.id)?.length || 0;
  }
  for (const run of [...snapshot.runs, ...(snapshot.plan_runs || []), ...(snapshot.release_runs || [])]) {
    const stream = counts.get(lookup.items.get(run.item_id || lookup.slices.get(run.slice_id)?.item_id)?.workstream);
    if (stream) stream.runs++;
  }
  const visibleStream = stream => stream && (selection.filter === 'all' ||
    (selection.filter === 'favorites' ? favorites.has(stream.ws.name) : stream.mineCount > 0));
  const streams = [...counts.values()].filter(stream => visibleStream(stream) && stream.ws.name.toLowerCase().includes(query));
  const matchesInFinder = query ? snapshot.items.filter(item => active(item) && matches(item) &&
    visibleStream(counts.get(item.workstream)) && (selection.filter !== 'mine' || mine.has(item.id))).slice(0, 8) : [];
  const ws = counts.get(selection.workstream)?.ws;
  title.textContent = ws?.name || 'Workstream overview';
  document.title = ws ? `${ws.name} · ${instanceName}` : instanceName;
  document.querySelector('main').prepend(title);
  countdowns = [];
  let lanes;
  if (ws) {
    lanes = workstreamView(ws, full, scoped, selection, lookup);
    if (selection.filter === 'mine' && !identity.split(',').some(name => name.trim())) lanes.unshift(finderEmpty(selection, '', 'board'));
  } else if (selection.workstream) {
    const notice = element('p', `No workstream named ${selection.workstream}. `, 'warning');
    notice.append(scopeLink('Show All', {...selection, workstream: '', item: ''}, 'unknown-workstream'));
    lanes = [notice];
  } else {
    lanes = overview(streams, selection, lookup, scoped.items.filter(item => active(item) && (!query || matches(item) ||
      item.workstream.toLowerCase().includes(query))), query);
  }
  if (selection.label && !full.items.some(item => item.labels?.includes(selection.label))) {
    const notice = element('p', `No items labelled ${selection.label}. `, 'warning');
    notice.append(scopeLink('Clear label', {...selection, item: '', label: ''}, 'unknown-label'));
    lanes.unshift(notice);
  }
  const attention = selection.filter === 'favorites' && !selection.workstream ? {
    ...scoped,
    runs: scoped.runs.filter(run => favorites.has(lookup.items.get(lookup.slices.get(run.slice_id)?.item_id)?.workstream)),
    planRuns: scoped.planRuns.filter(run => favorites.has(lookup.items.get(run.item_id)?.workstream)),
    releaseRuns: scoped.releaseRuns.filter(run => favorites.has(lookup.items.get(run.item_id)?.workstream)),
    slices: scoped.slices.filter(slice => favorites.has(slice.workstream)),
    flags: scoped.flags.filter(flag => favorites.has(subjectItem(flag.subject, lookup)?.workstream)),
  } : scoped;
  const views = {
    tabs: ['all', 'favorites', 'mine'].map(filter => scopeLink(filter[0].toUpperCase() + filter.slice(1),
      {...selection, filter, item: ''}, `tab:${filter}`, filter === selection.filter)),
    workstreams: finder(streams, selection, query, matchesInFinder, lookup), labels: labelsView(full.items, selection),
    attention: attentionView(attention, snapshot, lookup, selection), lanes, reviewers: [reviewersView(snapshot)], events: eventsView(selection, lookup, mine),
  };
  for (const [id, nodes] of Object.entries(views)) document.getElementById(id).replaceChildren(...nodes);
  for (const node of document.querySelectorAll('details')) if (expanded.has(node.dataset.key)) node.open = expanded.get(node.dataset.key);
  detailView(selection, lookup);
  if (headingFocused && !panel.open) title.focus({preventScroll: true});
  if (focusKey) {
    const focused = keyedNode(focusKey, panel.open ? panel : document);
    if (focused) {
      const container = focused.closest('details');
      if (container && focused.tagName !== 'SUMMARY') container.open = true;
      focused.focus({preventScroll: true});
    } else if (panel.open && !panel.contains(document.activeElement)) panel.querySelector('button').focus();
  }
}

function keyedNode(key, root = document) {
  return key && [...root.querySelectorAll('[data-key]')].find(node => node.dataset.key === key);
}

function setStatus(text, warning = false) {
  const status = document.getElementById('status');
  if (status.textContent !== text) status.textContent = text;
  status.hidden = !text;
  status.classList.toggle('warning', warning);
}

function setRail(open) {
  rail.classList.toggle('is-open', open);
  railToggle.setAttribute('aria-expanded', String(open));
}

function navigate(selection) {
  if (address(selection) !== address(scope())) history.pushState(null, '', address(selection));
  render();
}

document.addEventListener('click', event => {
  if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
  const anchor = event.target.closest('a[data-scope]') ||
    (!event.target.closest('a, button') && !window.getSelection().toString() && event.target.closest('[data-card]')?.querySelector('.card-title'));
  if (!anchor) return;
  event.preventDefault();
  const target = new URL(anchor.href);
  const item = target.searchParams.get('item');
  if (item && !panel.open) returnFocus = anchor.dataset.key;
  if (anchor.matches('.finder-link, .search-results a')) {
    setRail(false);
    search.value = '';
  }
  history.pushState(null, '', anchor.getAttribute('href'));
  render();
  if (!item && anchor.matches('.finder-link, .search-results a, .overview-card h2 a, .brand a')) title.focus();
});
window.addEventListener('popstate', render);
window.addEventListener('storage', event => {
  if (event.key === null || ['metronome.me', 'metronome.favorites'].includes(event.key)) {
    readStorage();
    render();
  }
});
panel.addEventListener('cancel', event => {
  event.preventDefault();
  closePanel();
});
railToggle.addEventListener('click', () => setRail(!rail.classList.contains('is-open')));
search.addEventListener('input', () => {
  if (search.value.trim()) setRail(true);
  render();
});
function saveIdentity() {
  identity = me.value.trim();
  me.value = identity;
  storage(store => identity ? store.setItem('metronome.me', identity) : store.removeItem('metronome.me'));
  render();
}
me.addEventListener('change', saveIdentity);

function visibleLinks(root, selector) {
  return [...root.querySelectorAll(selector)].filter(node => node.getClientRects().length);
}

document.addEventListener('keydown', event => {
  const {key, target} = event;
  if (panel.open) {
    if (key === 'Tab') {
      const links = visibleLinks(panel, 'a[href], button');
      const edge = event.shiftKey ? links.at(0) : links.at(-1);
      if (target === edge) {
        event.preventDefault();
        (event.shiftKey ? links.at(-1) : links.at(0)).focus();
      }
    }
    return;
  }
  if (event.ctrlKey || event.metaKey || event.altKey) return;
  let destination;
  if (key === 'Escape' && rail.classList.contains('is-open') && railToggle.getClientRects().length) {
    setRail(false);
    railToggle.focus();
  } else if (key === '/' && !target.matches('input, textarea, [contenteditable]')) {
    destination = search;
  } else if (target === me && key === 'Enter') {
    event.preventDefault();
    saveIdentity();
  } else if (target === search && ['ArrowDown', 'Enter'].includes(key)) {
    if (key === 'ArrowDown') {
      setRail(true);
      destination = rail.querySelector('#workstreams a');
    } else {
      const links = rail.querySelectorAll('.finder-link');
      if (links.length === 1) links[0].click();
    }
  } else if (target.matches('#workstreams a') && ['ArrowDown', 'ArrowUp'].includes(key)) {
    const links = visibleLinks(rail, '#workstreams a');
    destination = links[links.indexOf(target) + (key === 'ArrowDown' ? 1 : -1)];
  } else if (target.matches('.column .card-title')) {
    const column = target.closest('.column'), links = visibleLinks(column, '.card-title'), index = links.indexOf(target);
    if (key === 'Home') destination = links[0];
    if (key === 'End') destination = links.at(-1);
    if (key === 'ArrowDown') destination = links[index + 1];
    if (key === 'ArrowUp') destination = index > 0 && links[index - 1];
    if (key === 'ArrowRight' || key === 'ArrowLeft') {
      const step = key === 'ArrowRight' ? 'nextElementSibling' : 'previousElementSibling';
      for (let neighbor = column[step]; neighbor; neighbor = neighbor[step]) {
        const cards = visibleLinks(neighbor, '.card-title');
        if (cards.length) {
          destination = cards[Math.min(index, cards.length - 1)];
          break;
        }
      }
    }
  }
  if (destination) {
    event.preventDefault();
    destination.focus();
  }
});

async function getJSON(path) {
  const response = await fetch(path, {cache: 'no-store', signal: AbortSignal.timeout(15000)});
  if (!response.ok) throw new Error(`${path}: HTTP ${response.status}`);
  return {data: await response.json(), date: response.headers.get('Date')};
}

async function eventPage(after, limit) {
  return (await getJSON(`/v1/events?after=${after}&limit=${limit}`)).data;
}

async function readEvents(board) {
  let events = recent.slice();
  let last = events[events.length - 1];
  let reset = false;
  if (last) {
    const anchor = (await eventPage(last.seq - 1, 1))[0];
    if (!anchor || anchor.seq !== last.seq || anchor.id !== last.id) {
      events = [];
      last = undefined;
      reset = true;
    }
  }
  const index = {runs: new Map(reset ? [] : eventIndex.runs), planRuns: new Map(reset ? [] : eventIndex.planRuns),
    releaseRuns: new Map(reset ? [] : eventIndex.releaseRuns),
    flags: new Map(reset ? [] : eventIndex.flags)};
  for (const run of board.runs) index.runs.set(run.id, run.slice_id);
  for (const run of board.plan_runs || []) index.planRuns.set(run.id, run.item_id);
  for (const run of board.release_runs || []) index.releaseRuns.set(run.id, run.item_id);
  for (const flag of board.flags) index.flags.set(flag.id, flag);
  const lookup = lookupBoard(board, index);
  const activity = new Map(reset ? [] : lastActivity);
  let pending = [];
  function place(page) {
    for (const event of page) {
      const data = event.data || {};
      if (event.type === 'slice_claimed') index.runs.set(data.run_id, data.slice_id);
      if (event.type === 'plan_claimed') index.planRuns.set(data.run_id, data.item_id);
      if (event.type === 'release_claimed') index.releaseRuns.set(data.run_id, data.item_id);
      if (event.type === 'flag_raised') index.flags.set(data.flag_id, data);
      const {workstream} = eventPlacement(event, lookup);
      if (workstream) {
        if (!activity.has(workstream) || event.seq > activity.get(workstream).seq) activity.set(workstream, event);
      } else if (data.item_id || data.slice_id || data.run_id || data.subject || data.flag_id) pending.push(event);
    }
    pending = pending.slice(-eventLimit);
  }
  if (!reset) place(pendingEvents);
  let after = last ? last.seq : 0;
  while (true) {
    const page = await eventPage(after, pageSize);
    if (page.some((event, index) => event.seq <= (index ? page[index - 1].seq : after))) throw new Error('Event sequence changed; retrying');
    place(page);
    events = events.concat(page).slice(-eventLimit);
    if (page.length < pageSize) return {events, index, activity, pending};
    after = page[page.length - 1].seq;
  }
}

function updateConnection() {
  const live = document.getElementById('live');
  live.textContent = document.hidden ? 'Paused' : retrying ? 'Retrying' : 'Live';
  live.toggleAttribute('data-live', !document.hidden && !retrying);
}

async function refresh() {
  if (refreshing || document.hidden) return;
  clearTimeout(refreshTimer);
  refreshing = true;
  try {
    const {data: board, date} = await getJSON('/v1/board');
    const serverTime = date ? Date.parse(date) : NaN;
    const offset = Number.isFinite(serverTime) ? serverTime - Date.now() : 0;
    const {events, index, activity, pending} = await readEvents(board);
    changed = changes(board, events);
    snapshot = board;
    recent = events;
    eventIndex = index;
    lastActivity = activity;
    pendingEvents = pending;
    serverOffset = offset;
    render();
    setStatus(changed.size && lastUpdated ? `${changed.size} changes since ${lastUpdated.toLocaleTimeString()}` : '');
    lastUpdated = new Date();
    document.getElementById('updated').textContent = `Last updated ${lastUpdated.toLocaleTimeString()}`;
    retrying = false;
  } catch (error) {
    retrying = true;
    setStatus(lastUpdated ? `Not updated since ${lastUpdated.toLocaleTimeString()}: ${error.message}` : `Not yet updated: ${error.message}`, true);
  } finally {
    refreshing = false;
    updateConnection();
    if (!document.hidden) refreshTimer = setTimeout(refresh, 5000);
  }
}

document.addEventListener('visibilitychange', () => {
  clearTimeout(refreshTimer);
  updateConnection();
  if (!document.hidden) refresh();
});
setInterval(() => {
  if (!document.hidden) for (const entry of countdowns) updateLease(entry);
}, 1000);
const instanceName = document.querySelector('meta[name="application-name"]')?.content || 'Metronome';
document.getElementById('host').textContent = location.host;
readStorage();
updateConnection();
refresh();
