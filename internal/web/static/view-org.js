// Organisation and monthly delivery: the hierarchy on the left; summary figures, one metric selector
// driving one monthly trend, month and team detail, direct-report comparison, the comparison with the
// organisation and the repositories of the selected person or subtree on the right.

import {
  h, card, buildTable, Notes, numNode, naNode, isNA, count, na, fmtInt, fmtRate, fmtValue, fmtMonth, fmtDate,
  kindTag, chip, csvLink, api, filterParams, hrefFor, navigate, errorBox, monthAbbr,
  restricted, restrictedNode, isRestrictedNum, isShown, signTone, diffTone
} from './lib.js';
import { columnChart } from './chart.js';

// ---------------------------------------------------------------- measures of the trend selector

const NO_LOC = 'no commit in this selection has line statistics';

/** Commit LOC totals are unknown, not zero, when no commit of the selection has line statistics. */
function loc(a, value) {
  if (a.commits > 0 && a.loc_measured === 0) return na(NO_LOC);
  return { v: value, n: a.loc_measured };
}

const PM = 'active person-months';

/** A derived rate of an aggregate; rows without figures (withheld or absent) yield N/A instead of failing. */
function rate(a, key) {
  return (a && a.rates && a.rates[key]) || na('not available');
}

// group: the personal metric group a measure belongs to (commits | prs | reviews), or bugs.
export const METRICS = [
  { key: 'commits', group: 'commits', label: 'Commits', unit: 'commits', kind: 'int', get: (a) => count(a.commits) },
  { key: 'commit_people', group: 'commits', label: 'People committing', unit: 'people', kind: 'int', get: (a) => count(a.commit_people) },
  { key: 'commits_per_pm', group: 'commits', label: 'Commits per active person', unit: 'commits per active person-month', kind: 'rate', den: PM, get: (a) => rate(a, 'commits_per_pm') },
  { key: 'added', group: 'commits', label: 'LOC added', unit: 'lines', kind: 'int', den: 'commits with line statistics', get: (a) => loc(a, a.added) },
  { key: 'removed', group: 'commits', label: 'LOC removed', unit: 'lines', kind: 'int', den: 'commits with line statistics', get: (a) => loc(a, a.removed) },
  { key: 'net', group: 'commits', label: 'Net LOC (added − removed)', unit: 'lines', kind: 'int', den: 'commits with line statistics', get: (a) => loc(a, a.added - a.removed) },
  { key: 'added_per_pm', group: 'commits', label: 'LOC added per active person-month', unit: 'lines per active person-month', kind: 'rate', den: PM, get: (a) => rate(a, 'added_per_pm') },
  { key: 'removed_per_pm', group: 'commits', label: 'LOC removed per active person-month', unit: 'lines per active person-month', kind: 'rate', den: PM, get: (a) => rate(a, 'removed_per_pm') },
  { key: 'net_per_pm', group: 'commits', label: 'Net LOC per active person-month', unit: 'lines per active person-month', kind: 'rate', den: PM, get: (a) => rate(a, 'net_per_pm') },
  { key: 'prs_authored', group: 'prs', label: 'PRs authored', unit: 'PRs', kind: 'int', get: (a) => count(a.prs_authored) },
  { key: 'prs_completed', group: 'prs', label: 'PRs completed', unit: 'PRs', kind: 'int', get: (a) => count(a.prs_completed) },
  { key: 'prs_merged', group: 'prs', label: 'PRs merged into the contribution branch', unit: 'PRs', kind: 'int', get: (a) => count(a.prs_merged) },
  { key: 'revisions_per_pr', group: 'prs', label: 'Revisions per reviewed PR', unit: 'revisions per reviewed PR', kind: 'rate', den: 'reviewed PRs', get: (a) => rate(a, 'revisions_per_pr') },
  { key: 'one_revision_pct', group: 'prs', label: 'One-revision share', unit: '% of reviewed PRs', kind: 'pct', den: 'reviewed PRs', get: (a) => rate(a, 'one_revision_pct') },
  { key: 'cycle_median_seconds', group: 'prs', label: 'Median PR cycle time', unit: 'time from creation to completion', kind: 'duration', den: 'completed PRs', get: (a) => rate(a, 'cycle_median_seconds') },
  { key: 'participations', group: 'reviews', label: 'Review participations', unit: 'reviewer–PR participations', kind: 'int', get: (a) => count(a.participations) },
  { key: 'approvals', group: 'reviews', label: 'Approvals given', unit: 'PRs approved', kind: 'int', get: (a) => count(a.approvals) },
  { key: 'comments', group: 'reviews', label: 'Review comments written', unit: 'comments', kind: 'int', get: (a) => count(a.comments) },
  { key: 'bugs_raised', group: 'bugs', label: 'Bugs raised', unit: 'bugs', kind: 'int', bug: 'bugs_raised' },
  { key: 'bugs_resolved', group: 'bugs', label: 'Bugs resolved', unit: 'bugs', kind: 'int', bug: 'bugs_resolved' },
];

const METRIC_GROUPS = [
  ['commits', 'Commits and commit LOC'],
  ['prs', 'Pull requests'],
  ['reviews', 'Review participation'],
  ['bugs', 'Bugs (mapped teams)'],
];

const BUG_SCOPE = 'bugs are counted for mapped teams and initiatives, not per person or report';

/** Value of a measure for a month point or a team row. */
function metricValue(metric, row) {
  if (isRestricted(row)) return restricted();
  if (metric.bug) return row[metric.bug] === undefined ? na(BUG_SCOPE) : count(row[metric.bug]);
  return metric.get(row);
}

/** Personal metric group states; a team (subtree) view shows every group. */
function groupStates(scope) {
  const gs = { commits: 'visible', prs: 'visible', reviews: 'visible', info: {} };
  if (scope.mode !== 'self') return gs;
  for (const g of scope.groups || []) {
    gs[g.key] = g.state;
    gs.info[g.key] = g;
  }
  return gs;
}

function availableMetrics(scope, gs) {
  const hasBugs = scope.mode !== 'self' && (scope.monthly || []).some((m) => m.bugs_raised !== undefined);
  return METRICS.filter((m) => (m.group === 'bugs' ? hasBugs : gs[m.group] === 'visible'));
}

// ---------------------------------------------------------------- activity states

const STATES = {
  active: ['Active', 'Commits or pull requests recorded in this selection'],
  review_only: ['Review only', 'Review-only contributor: reviewed pull requests, no commits or authored pull requests in this selection'],
  none: ['No recorded activity', 'No commits, pull requests or reviews recorded in this selection'],
  restricted: ['Restricted', 'Individual and small-group values need the people role'],
  excluded: ['Excluded root', 'The root is excluded from totals by the root inclusion rule'],
};

function stateChip(state) {
  const [text, title] = STATES[state] || [state, ''];
  return chip(text, title, `state state-${state}`);
}

/**
 * Months, repositories and team rows the API withheld from this role: a month or repository carries
 * restricted: true, a team row state "restricted"; none of them has usable figures.
 */
function isRestricted(row) {
  return Boolean(row) && (row.restricted === true || row.state === 'restricted');
}

function restrictedCell() {
  return restrictedNode();
}

// ---------------------------------------------------------------- organisation tree

// View state of the hierarchy that outlives a re-render: expanded nodes, search text, panel open (narrow).
const tree = { expanded: null, lastNode: null, query: '', open: null };

function loadExpanded() {
  try {
    const raw = window.sessionStorage.getItem('ee-tree-expanded');
    if (raw) return new Set(JSON.parse(raw).map(Number));
  } catch {
    // storage unavailable: start from the default expansion
  }
  return null;
}

function saveExpanded() {
  try {
    window.sessionStorage.setItem('ee-tree-expanded', JSON.stringify([...tree.expanded]));
  } catch {
    // ignore
  }
}

function buildIndex(nodes) {
  const byId = new Map();
  for (const n of nodes) byId.set(n.id, { ...n, children: [] });
  let root = null;
  for (const n of byId.values()) {
    const parent = n.parent ? byId.get(n.parent) : null;
    if (parent) parent.children.push(n);
    else if (!root) root = n;
  }
  return { byId, root };
}

function renderTree(nodes, selectedId, narrow) {
  const { byId, root } = buildIndex(nodes);
  if (!root) return h('p', { class: 'empty' }, 'No organisation snapshot in this run.');
  const selected = byId.get(selectedId) || root;

  if (!tree.expanded) tree.expanded = loadExpanded() || new Set([root.id]);
  if (tree.lastNode !== selected.id) {
    // Keep the path to a newly selected person open.
    for (let p = selected.parent ? byId.get(selected.parent) : null; p; p = p.parent ? byId.get(p.parent) : null) tree.expanded.add(p.id);
    tree.lastNode = selected.id;
    saveExpanded();
  }

  const items = new Map(); // id → {li, toggle, group, link, node}
  const status = h('p', { class: 'tree-status', role: 'status', 'aria-live': 'polite' });

  const setExpanded = (id, open) => {
    const item = items.get(id);
    if (!item || !item.toggle) return;
    if (open) tree.expanded.add(id);
    else tree.expanded.delete(id);
    item.toggle.setAttribute('aria-expanded', open ? 'true' : 'false');
    item.toggle.setAttribute('aria-label', `${open ? 'Collapse' : 'Expand'} ${item.node.name}`);
    item.group.hidden = !open;
  };

  const build = (node, level) => {
    const hasKids = node.children.length > 0;
    const open = tree.expanded.has(node.id);
    const groupId = `tree-group-${node.id}`;
    const toggle = hasKids ? h('button', {
      type: 'button', class: 'tree-toggle', 'aria-expanded': open ? 'true' : 'false', 'aria-controls': groupId,
      'aria-label': `${open ? 'Collapse' : 'Expand'} ${node.name}`, tabindex: '-1', data: { fk: `toggle-${node.id}` },
      on: { click: () => { setExpanded(node.id, toggle.getAttribute('aria-expanded') !== 'true'); saveExpanded(); syncRoving(); } },
    }, h('span', { class: 'chev', 'aria-hidden': 'true' })) : h('span', { class: 'tree-spacer', 'aria-hidden': 'true' });

    let net;
    if (isRestrictedNum(node.net_per_pm)) net = restrictedNode(node.net_per_pm.na);
    else if (isNA(node.net_per_pm)) {
      const reason = (node.net_per_pm && node.net_per_pm.na) || 'not available';
      net = h('span', { class: 'na', title: reason }, 'N/A', h('span', { class: 'sr-only' }, ` (${reason})`));
    } else net = h('span', { class: signTone('net_per_pm', node.net_per_pm.v) || null }, fmtRate(node.net_per_pm.v));
    const tags = [];
    // The figures of a manager's row describe the subtree, so an own-activity state would mislead there.
    if (!node.in_totals) tags.push(stateChip('excluded'));
    else if (!hasKids && (node.activity === 'review_only' || node.activity === 'none')) tags.push(stateChip(node.activity));

    const link = h('a', {
      class: 'tree-node', href: hrefFor({ view: 'org', node: node.id === root.id ? 0 : node.id, mode: '' }),
      'aria-current': node.id === selected.id ? 'true' : null, tabindex: node.id === selected.id ? '0' : '-1', data: { fk: `tree-${node.id}` },
    },
    h('span', { class: 'tree-text' },
      h('span', { class: 'tree-name' }, node.name),
      h('span', { class: 'tree-title' }, node.title || ' '),
      tags.length ? h('span', { class: 'tree-tags' }, tags) : null),
    h('span', { class: 'tree-people num' }, hasKids ? fmtInt(node.descendants) : '', hasKids ? h('span', { class: 'sr-only' }, ' people below') : null),
    h('span', { class: 'tree-net num' }, net, h('span', { class: 'sr-only' }, ' net commit LOC per active person-month')));

    const group = hasKids ? h('ul', { class: 'tree-group', id: groupId, hidden: !open }, node.children.map((c) => build(c, level + 1))) : null;
    const li = h('li', { class: 'tree-item', data: { nodeId: node.id, level } },
      h('div', { class: `tree-row${node.id === selected.id ? ' is-selected' : ''}` }, toggle, link), group);
    items.set(node.id, { li, toggle: hasKids ? toggle : null, group, link, node });
    return li;
  };

  const list = h('ul', {
    class: 'tree',
    'aria-label': 'Organisation hierarchy. Arrow keys move between people, right and left expand and collapse, Enter selects.',
  }, build(root, 0));

  // Roving tabindex: the hierarchy is one tab stop. Arrow keys walk the visible people and fold the levels.
  const visibleLinks = () => [...list.querySelectorAll('a.tree-node')].filter(isShown);
  const setRoving = (link) => {
    for (const item of items.values()) item.link.tabIndex = item.link === link ? 0 : -1;
  };
  const syncRoving = () => {
    if (!list.isConnected) return;
    const links = visibleLinks();
    if (links.length && !links.some((a) => a.tabIndex === 0)) setRoving(links[0]);
  };
  list.addEventListener('focusin', (e) => {
    if (e.target.classList && e.target.classList.contains('tree-node')) setRoving(e.target);
  });
  window.requestAnimationFrame(syncRoving);

  // Search filters in place: matches and the path to them stay visible.
  const applySearch = (text) => {
    tree.query = text;
    const q = text.trim().toLowerCase();
    if (!q) {
      for (const [id, item] of items) {
        item.li.hidden = false;
        item.li.classList.remove('is-match', 'is-context');
        if (item.group) item.group.hidden = !tree.expanded.has(id);
        if (item.toggle) item.toggle.setAttribute('aria-expanded', tree.expanded.has(id) ? 'true' : 'false');
      }
      status.textContent = '';
      syncRoving();
      return;
    }
    let matches = 0;
    const visit = (node) => {
      const self = `${node.name} ${node.title || ''}`.toLowerCase().includes(q);
      let below = false;
      for (const c of node.children) below = visit(c) || below;
      const item = items.get(node.id);
      item.li.hidden = !(self || below);
      item.li.classList.toggle('is-match', self);
      item.li.classList.toggle('is-context', !self && below);
      if (item.group) item.group.hidden = !below;
      if (item.toggle) item.toggle.setAttribute('aria-expanded', below ? 'true' : 'false');
      if (self) matches += 1;
      return self || below;
    };
    visit(root);
    status.textContent = matches === 1 ? '1 person matches' : `${fmtInt(matches)} people match`;
    syncRoving();
  };

  const search = h('input', {
    type: 'search', id: 'tree-search', class: 'tree-search', placeholder: 'Search name or title', autocomplete: 'off',
    'aria-label': 'Search the organisation by name or title', data: { fk: 'tree-search' },
    on: {
      input: (e) => applySearch(e.target.value),
      keydown: (e) => {
        if (e.key === 'ArrowDown') {
          const first = visibleLinks()[0];
          if (first) { e.preventDefault(); first.focus(); }
        }
      },
    },
  });
  search.value = tree.query;

  list.addEventListener('keydown', (e) => {
    const row = e.target.closest ? e.target.closest('.tree-item') : null;
    if (!row) return;
    const id = Number(row.dataset.nodeId);
    const item = items.get(id);
    const links = visibleLinks();
    const at = links.indexOf(item.link);
    const focus = (el) => { if (el) { e.preventDefault(); el.focus(); } };
    const open = item.toggle && item.toggle.getAttribute('aria-expanded') === 'true';
    switch (e.key) {
      case 'ArrowDown': focus(links[at + 1]); break;
      case 'ArrowUp': focus(links[at - 1]); break;
      case 'Home': focus(links[0]); break;
      case 'End': focus(links[links.length - 1]); break;
      case 'ArrowRight':
        if (item.toggle && !open) { e.preventDefault(); setExpanded(id, true); saveExpanded(); } else if (open) focus(links[at + 1]);
        break;
      case 'ArrowLeft':
        if (open) { e.preventDefault(); setExpanded(id, false); saveExpanded(); } else if (item.node.parent && items.get(item.node.parent)) focus(items.get(item.node.parent).link);
        break;
      case ' ':
        if (e.target === item.link) { e.preventDefault(); item.link.click(); }
        break;
      default:
    }
  });

  const setAll = (open) => {
    for (const [id, item] of items) if (item.toggle) setExpanded(id, open || id === root.id);
    saveExpanded();
    if (tree.query) applySearch(tree.query);
    syncRoving();
  };

  const tools = h('div', { class: 'tree-tools' },
    search,
    h('div', { class: 'tree-buttons' },
      h('button', { type: 'button', class: 'btn small', data: { fk: 'tree-expand-all' }, on: { click: () => setAll(true) } }, 'Expand all'),
      h('button', { type: 'button', class: 'btn small', data: { fk: 'tree-collapse-all' }, on: { click: () => setAll(false) } }, 'Collapse all')));

  const head = h('div', { class: 'tree-head', 'aria-hidden': 'true' },
    h('span', null, 'Name · title'),
    h('span', { class: 'num', title: 'People below this person, at every level' }, 'People'),
    h('span', { class: 'num', title: 'Net commit LOC per active person-month of the subtree, under the current filters' }, 'Net LOC/pm'));

  const scroller = h('div', { class: 'tree-scroll', id: 'tree-scroll' }, list);
  const keys = h('p', { class: 'tree-keys', 'aria-hidden': 'true' }, '↑ ↓ move · ← → fold · Enter select');
  const body = [tools, status, head, scroller, keys];
  if (tree.query) applySearch(tree.query);

  const headcount = `${fmtInt(nodes.length)} people`;
  let panel;
  if (narrow) {
    panel = h('details', { class: 'card tree-panel', id: 'tree-panel', open: tree.open === true },
      h('summary', { data: { fk: 'tree-summary' } }, h('h2', null, 'Organisation'), h('span', { class: 'muted' }, headcount)),
      body);
    panel.addEventListener('toggle', () => { tree.open = panel.open; });
  } else {
    panel = h('section', { class: 'card tree-panel', id: 'tree-panel', 'aria-labelledby': 'tree-h' },
      h('div', { class: 'card-head' }, h('h2', { id: 'tree-h' }, 'Organisation'), h('span', { class: 'muted' }, headcount)),
      body);
  }
  return panel;
}

// ---------------------------------------------------------------- summary figures

/** One summary figure. denominator is a function: it is only evaluated when the value exists. */
function stat(key, label, num, kind, unit, denominator) {
  const missing = isNA(num);
  let figure;
  if (isRestrictedNum(num)) figure = restrictedNode(num.na);
  else if (missing) figure = naNode(num && num.na, null);
  else figure = h('span', { class: `figure ${signTone(key, num.v)}`.trim() }, fmtValue(num.v, kind));
  return h('div', { class: 'stat', data: { stat: key } },
    h('dt', null, label),
    h('dd', { class: 'stat-value' }, figure, ' ', h('span', { class: 'unit' }, unit)),
    h('dd', { class: 'stat-den' }, missing ? ((num && num.na) || 'not available') : denominator(num)));
}

function perActive(num) {
  if (isNA(num)) return `per active person: N/A (${(num && num.na) || 'not available'})`;
  return `${fmtRate(num.v)} per active person · ${fmtInt(num.n)} active ${num.n === 1 ? 'person' : 'people'}`;
}

function teamSummary(scope) {
  const a = scope.summary || {};
  return h('dl', { class: 'stats' },
    stat('net_per_pm', 'Net commit LOC per active person-month', rate(a, 'net_per_pm'), 'rate', 'lines', (n) => `${fmtInt(n.n)} ${PM}`),
    stat('revisions_per_pr', 'Revisions per reviewed PR', rate(a, 'revisions_per_pr'), 'rate', 'revisions', (n) => `${fmtInt(n.n)} reviewed PRs`),
    stat('prs_completed', 'PRs completed', count(a.prs_completed), 'int', 'PRs', () => perActive(rate(a, 'completed_per_active'))),
    stat('participations', 'PRs reviewed', count(a.participations), 'int', 'reviewer–PR participations', () => perActive(rate(a, 'reviews_per_active'))));
}

// Figures of the personal view, by metric group. The first entry of each group is its headline figure.
const PERSONAL = {
  commits: [
    ['net_per_pm', 'Net commit LOC per active person-month', (a) => rate(a, 'net_per_pm'), 'rate', 'lines', (n) => `${fmtInt(n.n)} ${PM}`],
    ['commits', 'Commits', (a) => count(a.commits), 'int', 'commits', (n, a) => `${fmtInt(a.months_with_commits)} months with commits`],
    ['added', 'LOC added', (a) => loc(a, a.added), 'int', 'lines', (n, a) => `${fmtInt(a.loc_measured)} of ${fmtInt(a.commits)} commits measured`],
    ['removed', 'LOC removed', (a) => loc(a, a.removed), 'int', 'lines', (n, a) => `${fmtInt(a.loc_measured)} of ${fmtInt(a.commits)} commits measured`],
  ],
  prs: [
    ['prs_completed', 'PRs completed', (a) => count(a.prs_completed), 'int', 'PRs', (n, a) => `${fmtInt(a.prs_authored)} authored · ${fmtInt(a.prs_merged)} merged`],
    ['revisions_per_pr', 'Revisions per reviewed PR', (a) => rate(a, 'revisions_per_pr'), 'rate', 'revisions', (n) => `${fmtInt(n.n)} reviewed PRs`],
    ['cycle_median_seconds', 'Median PR cycle time', (a) => rate(a, 'cycle_median_seconds'), 'duration', 'elapsed', (n) => `${fmtInt(n.n)} completed PRs`],
  ],
  reviews: [
    ['participations', 'PRs reviewed', (a) => count(a.participations), 'int', 'reviewer–PR participations', () => 'comment or vote on another author’s PR'],
    ['approvals', 'Approvals given', (a) => count(a.approvals), 'int', 'PRs approved', () => 'distinct PRs approved'],
    ['comments', 'Review comments written', (a) => count(a.comments), 'int', 'comments', () => 'including replies'],
  ],
};

function personalSummary(scope, gs) {
  const blocks = [];
  for (const key of ['commits', 'prs', 'reviews']) {
    const state = gs[key];
    if (state === 'hidden') continue; // verified inactivity: no heading, no figures
    const info = gs.info[key] || {};
    const partial = info.coverage === 'partial';
    const head = h('div', { class: 'group-head' },
      h('h3', { id: `group-${key}-h` }, info.label || key),
      partial ? chip(state === 'unknown' ? 'Coverage unknown' : 'Partial coverage', info.reason, 'coverage') : null);
    let body;
    if (state === 'unknown') {
      // Nothing was found, but the source is incomplete: one N/A with its reason, never a row of zeros.
      const reason = info.reason || 'coverage incomplete';
      body = h('p', { class: 'group-na' }, naNode(reason, null), ' ', h('span', { class: 'coverage-reason' }, reason));
    } else {
      if (partial && info.reason) head.append(h('span', { class: 'coverage-reason' }, info.reason));
      const a = scope.summary || {};
      body = h('dl', { class: 'stats' }, PERSONAL[key].map(([id, label, get, kind, unit, den]) => stat(id, label, get(a), kind, unit, (num) => den(num, a))));
    }
    blocks.push(h('section', { class: 'group-block', data: { group: key, state }, 'aria-labelledby': `group-${key}-h` }, head, body));
  }
  return blocks;
}

// ---------------------------------------------------------------- trend

function trendSection(st, scope, metrics, metric, ctx) {
  const months = scope.monthly.map((m) => ({ month: m.month, partial: m.partial }));
  const values = scope.monthly.map((m) => metricValue(metric, m));

  const select = h('select', {
    id: 'metric-select', data: { fk: 'metric-select' },
    on: { change: (e) => navigate({ metric: e.target.value }) },
  });
  for (const [groupKey, groupLabel] of METRIC_GROUPS) {
    const options = metrics.filter((m) => m.group === groupKey);
    if (!options.length) continue;
    select.append(h('optgroup', { label: groupLabel }, options.map((m) => h('option', { value: m.key, selected: m.key === metric.key }, m.label))));
  }
  select.value = metric.key;

  const toggleMonth = (month) => navigate({ month: st.month === month ? '' : month });

  const figure = h('figure', { class: 'chart-fig' },
    h('figcaption', null, h('strong', { id: 'trend-title' }, metric.label), ' ', h('span', { class: 'muted' }, 'per month')));
  columnChart(figure, {
    months, kind: metric.kind, unit: metric.unit, selected: ctx.month, onSelect: toggleMonth,
    label: `${metric.label} per month, ${metric.unit}`,
    series: [{ label: metric.label, values, den: metric.den }],
  });

  const notes = new Notes();
  const table = buildTable({
    id: 'trend', label: `${metric.label} per month`, sortable: false,
    rowKey: (row) => row.m.month,
    rowClass: (row) => (row.m.month === ctx.month ? 'is-selected' : ''),
    rows: scope.monthly.map((m, i) => ({ m, num: values[i] })),
    columns: [
      {
        key: 'month', label: 'Month', head: true, value: (row) => row.m.month,
        cell: (row) => [
          h('button', {
            type: 'button', class: 'link', 'aria-pressed': row.m.month === ctx.month ? 'true' : 'false',
            title: row.m.month === ctx.month ? 'Clear month' : 'Show month and team detail',
            data: { fk: `trend-row-${row.m.month}` }, on: { click: () => toggleMonth(row.m.month) },
          }, fmtMonth(row.m.month)),
          row.m.partial ? [' ', chip('month-to-date', 'Partial month: data through the reporting cutoff', 'mtd')] : null,
        ],
      },
      { key: 'value', label: metric.label, unit: metric.unit, num: true, value: (row) => (isNA(row.num) ? null : row.num.v), cell: (row) => numNode(row.num, metric.kind, notes, { tone: isNA(row.num) ? '' : signTone(metric.key, row.num.v) }) },
      metric.den ? { key: 'sample', label: 'Sample', unit: metric.den, num: true, value: (row) => (isNA(row.num) ? null : row.num.n), cell: (row) => (isNA(row.num) ? '—' : fmtInt(row.num.n)) } : null,
    ],
  });

  const tableBox = h('div', { id: 'trend-table', class: 'trend-table', hidden: !st.table }, table, notes.render());
  const controls = [
    h('label', { class: 'field', for: 'metric-select' }, 'Measure'),
    select,
    h('button', {
      type: 'button', class: 'btn small', 'aria-expanded': st.table ? 'true' : 'false', 'aria-controls': 'trend-table',
      data: { fk: 'trend-table-toggle' }, on: { click: () => navigate({ table: !st.table }, { replace: true }) },
    }, 'Table'),
    csvLink('monthly', ctx.exportParams, 'the monthly trend'),
  ];
  return card('Monthly trend', { id: 'trend', tags: kindTag('monthly flow'), controls }, figure, tableBox);
}

// ---------------------------------------------------------------- month and team detail

/** Name cell of a team row. Every state other than plain activity is spelled out under the name. */
function rowName(row, scope) {
  if (row.kind === 'total') return h('span', { class: 'row-name' }, 'Total', h('span', { class: 'row-sub' }, 'reconciled'));
  const node = row.node || scope.node;
  const state = row.state && row.state !== 'active' ? h('span', { class: 'row-state' }, stateChip(row.state)) : null;
  if (row.kind === 'own') {
    return h('span', { class: 'row-name' }, node.name, h('span', { class: 'row-sub' }, scope.mode === 'self' ? node.title : 'own work'), state);
  }
  return h('span', { class: 'row-name' },
    h('a', { href: hrefFor({ view: 'org', node: node.id, mode: '' }), data: { fk: `drill-${node.id}` }, title: `Open ${node.name}` }, node.name),
    h('span', { class: 'row-sub' }, node.title), state);
}

function nameSortValue(row) {
  return row.node ? row.node.name : '';
}

/** A count column of a team row; restricted rows and unknown personal groups never show a zero. */
function countColumn(key, label, unit, group, gs, notes, get, title) {
  if (gs[group] === 'hidden') return null;
  return {
    key, label, unit, title, num: true,
    value: (row) => (isRestricted(row) || gs[group] === 'unknown' ? null : get(row)),
    cell: (row) => {
      if (isRestricted(row)) return restrictedCell();
      if (gs[group] === 'unknown') return naNode((gs.info[group] || {}).reason, notes);
      return fmtInt(get(row));
    },
  };
}

function numColumn(key, label, unit, group, gs, notes, kind, get, den) {
  if (gs[group] === 'hidden') return null;
  const pick = (row) => (gs[group] === 'unknown' ? na((gs.info[group] || {}).reason) : get(row));
  return {
    key, label, unit, num: true,
    value: (row) => (isRestricted(row) || isNA(pick(row)) ? null : pick(row).v),
    cell: (row) => (isRestricted(row) ? restrictedCell() : numNode(pick(row), kind, notes, den ? { den } : {})),
  };
}

function splitTeam(rows) {
  return {
    top: rows.filter((r) => r.kind === 'own'),
    reports: rows.filter((r) => r.kind === 'report'),
    foot: rows.filter((r) => r.kind === 'total'),
  };
}

function monthSection(st, scope, data, gs, ctx) {
  const label = fmtMonth(ctx.month);
  const clear = h('button', { type: 'button', class: 'btn small', data: { fk: 'month-clear' }, on: { click: () => navigate({ month: '' }) } }, 'Clear month');
  const tags = [kindTag('monthly flow')];
  const monthExport = { ...ctx.exportParams, from: ctx.month, to: ctx.month }; // the same exports, narrowed to the month
  if (data.monthErr) return card(`${label} · month and team detail`, { id: 'month-detail', tags, controls: clear }, errorBox(data.monthErr));
  const mv = data.month;
  if (mv.partial) tags.push(chip('month-to-date', 'Partial month: data through the reporting cutoff', 'mtd'));

  const notes = new Notes();
  const { top, reports, foot } = splitTeam(mv.team || []);
  const teamTable = buildTable({
    id: 'mteam', label: `Team detail for ${label}`,
    top: reports.length || foot.length ? top : [], rows: reports.length || foot.length ? reports : top, foot,
    rowKey: (row) => (row.kind === 'report' ? `report-${row.node.id}` : row.kind),
    columns: [
      { key: 'name', label: scope.mode === 'self' ? 'Person' : 'Person or team', head: true, cls: 'name-col', value: nameSortValue, cell: (row) => rowName(row, scope) },
      numColumn('revisions_per_pr', 'Revisions per reviewed PR', 'n = PRs', 'prs', gs, notes, 'rate', (row) => rate(row, 'revisions_per_pr'), true),
      countColumn('commits', 'Commits', '', 'commits', gs, notes, (row) => row.commits),
      countColumn('prs_merged', 'PRs merged', '', 'prs', gs, notes, (row) => row.prs_merged),
      countColumn('prs_completed', 'PRs completed', '', 'prs', gs, notes, (row) => row.prs_completed),
      countColumn('participations', 'PRs reviewed', '', 'reviews', gs, notes, (row) => row.participations, 'Reviewer–PR participations'),
      countColumn('approvals', 'Approvals', '', 'reviews', gs, notes, (row) => row.approvals),
      countColumn('comments', 'Comments', '', 'reviews', gs, notes, (row) => row.comments),
      numColumn('net', 'Net commit LOC', 'lines', 'commits', gs, notes, 'int', (row) => loc(row, row.added - row.removed)),
    ],
  });

  const repoNotes = new Notes();
  const monthRepos = mv.repos || [];
  const sum = (key) => monthRepos.reduce((acc, r) => acc + r[key], 0);
  // No derived total when a repository is withheld: the sum would under-report, and could disclose the row.
  const showTotal = monthRepos.length > 1 && !monthRepos.some(isRestricted);
  const repoTable = buildTable({
    id: 'mrepos', label: `Repositories in ${label}`,
    rows: monthRepos, rowKey: (row) => row.repo_id,
    foot: showTotal ? [{ total: true, name: 'Total', commits: sum('commits'), prs_merged: sum('prs_merged'), participations: sum('participations') }] : [],
    empty: `No repository activity in ${label}.`,
    columns: [
      { key: 'name', label: 'Repository', head: true, value: (row) => row.name, cell: (row) => row.name },
      countColumn('commits', 'Commits', '', 'commits', gs, repoNotes, (row) => row.commits),
      countColumn('prs_merged', 'PRs merged', '', 'prs', gs, repoNotes, (row) => row.prs_merged),
      countColumn('participations', 'PRs reviewed', 'participations', 'reviews', gs, repoNotes, (row) => row.participations),
    ],
  });

  return card(`${label} · month and team detail`, { id: 'month-detail', tags, controls: [csvLink('team', monthExport, `team detail for ${label}`), clear] },
    teamTable, notes.render(),
    h('h3', { class: 'sub-head' }, `Repositories in ${label}`, ' ', csvLink('repos', monthExport, `repositories in ${label}`)),
    repoTable, repoNotes.render());
}

// ---------------------------------------------------------------- direct-report comparison

/** Signed horizontal bar: the same neutral colour on both sides of the zero line. */
function inlineBar(value, lo, hi) {
  if (value === null || hi === lo) return null;
  const span = hi - lo;
  const zero = ((0 - lo) / span) * 100;
  const at = ((value - lo) / span) * 100;
  const left = Math.min(zero, at);
  const width = Math.max(Math.abs(at - zero), value === 0 ? 0 : 1);
  return h('span', { class: 'hbar', 'aria-hidden': 'true' },
    h('span', { class: 'hbar-fill', css: { left: `${left}%`, width: `${width}%` } }),
    h('span', { class: 'hbar-zero', css: { left: `${zero}%` } }));
}

function reportsSection(st, scope, data, metric, ctx) {
  const { top, reports, foot } = splitTeam(scope.team || []);
  const notes = new Notes();
  const value = (row) => (isRestricted(row) ? null : metricValue(metric, row));
  const known = [...top, ...reports].map(value).filter((num) => num && !isNA(num)).map((num) => num.v);
  const lo = Math.min(0, ...known);
  const hi = Math.max(0, ...known);

  const monthRows = new Map();
  if (ctx.month && data.month) {
    for (const row of data.month.team) monthRows.set(row.kind === 'report' ? `report-${row.node.id}` : row.kind, row);
  }
  const keyOf = (row) => (row.kind === 'report' ? `report-${row.node.id}` : row.kind);
  const monthValue = (row) => {
    const m = monthRows.get(keyOf(row));
    return m && !isRestricted(m) ? metricValue(metric, m) : null;
  };

  const table = buildTable({
    id: 'team', label: `Direct reports: ${metric.label}`,
    top, rows: reports, foot, rowKey: keyOf,
    empty: 'No direct reports.',
    columns: [
      { key: 'name', label: 'Person or team', head: true, cls: 'name-col', value: nameSortValue, cell: (row) => rowName(row, scope) },
      {
        key: 'value', label: metric.label, unit: metric.unit, num: true, cls: 'measure',
        value: (row) => { const num = value(row); return num && !isNA(num) ? num.v : null; },
        cell: (row) => {
          if (isRestricted(row)) return restrictedCell();
          const num = value(row);
          return [numNode(num, metric.kind, notes, { tone: isNA(num) ? '' : signTone(metric.key, num.v) }), row.kind === 'total' ? null : inlineBar(isNA(num) ? null : num.v, lo, hi)];
        },
      },
      metric.den ? {
        key: 'sample', label: 'Sample', unit: metric.den, num: true,
        value: (row) => { const num = value(row); return num && !isNA(num) ? num.n : null; },
        cell: (row) => { const num = value(row); return num && !isNA(num) ? fmtInt(num.n) : '—'; },
      } : null,
      monthRows.size ? {
        key: 'month', label: fmtMonth(ctx.month), unit: metric.unit, num: true,
        value: (row) => { const num = monthValue(row); return num && !isNA(num) ? num.v : null; },
        cell: (row) => { const num = monthValue(row); return num ? numNode(num, metric.kind, notes, { tone: isNA(num) ? '' : signTone(metric.key, num.v) }) : restrictedCell(); },
      } : null,
      {
        key: 'people', label: 'Descendants', unit: 'people', num: true, title: 'People below, at every level',
        value: (row) => (row.kind === 'total' ? scope.headcount : row.kind === 'report' ? row.node.descendants : null),
        cell: (row) => (row.kind === 'total' ? fmtInt(scope.headcount) : row.kind === 'report' && row.node.descendants ? fmtInt(row.node.descendants) : '—'),
      },
    ],
  });
  return card('Direct-report comparison', {
    id: 'reports', tags: [h('span', { class: 'muted', id: 'reports-measure' }, metric.label), kindTag('cumulative')],
    controls: csvLink('team', ctx.exportParams, 'the direct-report table'),
  }, table, notes.render());
}

// ---------------------------------------------------------------- comparison with the organisation

const COMPARE_GROUP = {
  net_per_pm: 'commits', added_per_pm: 'commits', removed_per_pm: 'commits', commits_per_pm: 'commits', commit_people: 'commits',
  months_with_commits: 'commits', commits: 'commits', coverage_pct: 'commits', pass_pct: 'commits',
  completed_per_active: 'prs', cycle_median_seconds: 'prs', revisions_per_pr: 'prs', one_revision_pct: 'prs',
  avg_review_iterations: 'prs', avg_max_review_iterations: 'prs', prs_completed: 'prs', prs_merged: 'prs',
  reviews_per_active: 'reviews', approvals_per_active: 'reviews', comments_per_active: 'reviews', participations: 'reviews',
};

// Inventories are states at an instant; everything else in the table is pooled over the period.
const AS_OF = new Set(['headcount', 'coverage_pct', 'pass_pct', 'bugs_open', 'bug_ongoing_running', 'qa_automation_pct',
  'open_critical_high', 'open_dependency', 'secrets_exposed']);

function compareKind(row) {
  if (row.unit === '%') return 'pct';
  if (row.unit === 'duration') return 'duration';
  return row.kind === 'count' ? 'int' : 'rate';
}

function compareSection(scope, gs) {
  const notes = new Notes();
  const rows = scope.compare.filter((row) => gs[COMPARE_GROUP[row.key]] !== 'hidden');
  const groups = [];
  for (const row of rows) {
    let g = groups.find((x) => x.label === row.group);
    if (!g) groups.push(g = { label: row.group, rows: [] });
    g.rows.push(row);
  }
  const selectedOf = (row) => (gs[COMPARE_GROUP[row.key]] === 'unknown' ? na((gs.info[COMPARE_GROUP[row.key]] || {}).reason) : row.selected);
  const table = buildTable({
    id: 'compare', label: 'Comparison with the organisation', sortable: false, groups, rowKey: (row) => row.key,
    columns: [
      {
        key: 'measure', label: 'Measure', unit: 'unit', head: true, value: (row) => row.label,
        cell: (row) => [row.label, AS_OF.has(row.key) ? [' ', kindTag('as of')] : null, h('span', { class: 'unit-inline' }, row.unit === 'duration' ? 'time' : row.unit)],
      },
      { key: 'selected', label: 'Selected', num: true, value: (row) => row.selected.v, cell: (row) => { const n = selectedOf(row); return numNode(n, compareKind(row), notes, { tone: isNA(n) ? '' : signTone(row.key, n.v) }); } },
      { key: 'org', label: 'Organisation', num: true, value: (row) => row.org.v, cell: (row) => numNode(row.org, compareKind(row), notes, { tone: isNA(row.org) ? '' : signTone(row.key, row.org.v) }) },
      {
        key: 'diff', label: 'Difference', num: true, title: '100 × (selected − organisation) / organisation',
        value: (row) => row.diff_pct.v,
        cell: (row) => {
          if (row.kind === 'count') return h('span', { class: 'muted', title: 'Absolute count: no relative difference' }, '—', h('span', { class: 'sr-only' }, ' not applicable: absolute count'));
          if (gs[COMPARE_GROUP[row.key]] === 'unknown') return naNode('selected value not available', notes);
          // Green on the better side of the organisation, red on the worse side; small gaps and measures without a
          // better direction stay neutral.
          return numNode(row.diff_pct, 'diff', notes, { tone: isNA(row.diff_pct) ? '' : diffTone(row.key, row.diff_pct.v) });
        },
      },
      {
        key: 'n', label: 'Sample size', unit: 'selected · organisation', num: true, value: (row) => row.selected.n,
        cell: (row) => {
          if (row.kind === 'count') return h('span', { class: 'muted' }, '—');
          const sel = selectedOf(row);
          return `${isNA(sel) ? '—' : fmtInt(sel.n)} · ${isNA(row.org) ? '—' : fmtInt(row.org.n)}`;
        },
      },
    ],
  });
  const q = scope.quality || {};
  const footer = scope.mode !== 'self' && q.teams && q.teams.length
    ? h('p', { class: 'muted small' }, `Quality rows cover mapped teams: ${q.teams.join(', ')}. `, h('a', { href: hrefFor({ view: 'initiatives' }) }, 'Initiatives and quality'))
    : null;
  return card('Comparison with the organisation', { id: 'compare', tags: kindTag('cumulative') }, table, notes.render(), footer);
}

// ---------------------------------------------------------------- repositories

function repoDetail(repo, scope, gs) {
  const months = scope.monthly;
  const series = [
    ['commits', 'Commits', 0],
    ['prs', 'PRs merged', 1],
    ['reviews', 'PRs reviewed', 2],
  ].filter(([group]) => gs[group] !== 'hidden');
  const data = repo.series || [];
  const max = Math.max(1, ...data.flatMap((m) => series.map(([, , i]) => m[i])));

  const head = h('tr', null, h('th', { scope: 'col' }, 'Per month'),
    months.map((m) => h('th', { scope: 'col', class: 'num' }, monthAbbr(m.month), h('span', { class: 'unit' }, m.partial ? 'MTD' : m.month.slice(2, 4)))));
  const body = series.map(([group, label, i]) => h('tr', null,
    h('th', { scope: 'row' }, label),
    months.map((m, mi) => {
      const v = data[mi] ? data[mi][i] : null;
      if (v === null || gs[group] === 'unknown') return h('td', { class: 'num' }, 'N/A');
      return h('td', { class: 'num mini-cell' },
        h('span', { class: 'mini', 'aria-hidden': 'true' }, h('span', { class: `mini-bar${m.partial ? ' mtd' : ''}`, css: { height: `${Math.round((v / max) * 100)}%` } })),
        fmtInt(v));
    })));
  const seriesTable = h('div', { class: 'table-wrap', role: 'region', 'aria-label': `Monthly series of ${repo.name}` },
    h('table', { class: 'data series' }, h('caption', { class: 'sr-only' }, `Monthly commits, merges and reviews in ${repo.name}`), h('thead', null, head), h('tbody', null, body)));

  const notes = new Notes();
  const fact = (label, value) => h('div', null, h('dt', null, label), h('dd', null, value));
  const facts = h('dl', { class: 'facts' },
    fact('Default ref', repo.default_ref || '—'),
    fact('Contribution ref', repo.contribution_ref || '—'),
    fact('Branch inference', repo.inference ? repo.inference.toLowerCase() : 'none recorded'),
    gs.commits === 'visible' ? fact('LOC concentration', [numNode(repo.churn_share_pct, 'pct', notes), isNA(repo.churn_share_pct) ? null : h('span', { class: 'den' }, ` of ${fmtInt(repo.churn_share_pct.n)} changed lines`)]) : null,
    gs.commits === 'visible' ? fact('LOC coverage', [numNode(repo.loc_coverage_pct, 'pct', notes), isNA(repo.loc_coverage_pct) ? null : h('span', { class: 'den' }, ` of ${fmtInt(repo.loc_coverage_pct.n)} commits`)]) : null,
    gs.commits === 'visible' ? fact('LOC added / removed', `${fmtInt(repo.added)} / ${fmtInt(repo.removed)} lines`) : null,
    gs.prs === 'visible' ? fact('PRs completed', fmtInt(repo.prs_completed)) : null,
    fact('Analysis', repo.quality && repo.quality.analysed_at ? [kindTag('as of', fmtDate(repo.quality.analysed_at))] : 'none'));
  return h('div', { class: 'repo-detail' }, facts, notes.render(),
    h('p', { class: 'muted small' }, kindTag('monthly flow'), ' shared scale · ', h('a', { href: '#/sources' }, 'Branch rules and inference distribution')),
    seriesTable);
}

function reposSection(st, scope, gs, ctx) {
  const notes = new Notes();
  // Analysis figures describe the repository, not people: they stay visible on a withheld row.
  const q = (key, kind) => ({
    num: true,
    value: (row) => (isNA((row.quality || {})[key]) ? null : row.quality[key].v),
    cell: (row) => numNode((row.quality || {})[key], kind, notes),
  });
  const table = buildTable({
    id: 'repos', label: 'Repositories', rows: scope.repos, rowKey: (row) => row.repo_id,
    empty: 'No repository activity in this selection.',
    rowClass: (row) => (row.repo_id === st.repo ? 'is-open' : ''),
    detail: (row) => (row.repo_id === st.repo && !isRestricted(row) ? repoDetail(row, scope, gs) : null),
    columns: [
      {
        key: 'name', label: 'Repository', head: true, value: (row) => row.name,
        cell: (row) => (isRestricted(row) ? row.name : h('button', {
          type: 'button', class: 'link expander', 'aria-expanded': row.repo_id === st.repo ? 'true' : 'false',
          data: { fk: `repo-${row.repo_id}` }, on: { click: () => navigate({ repo: row.repo_id === st.repo ? 0 : row.repo_id }, { replace: true }) },
        }, h('span', { class: 'chev', 'aria-hidden': 'true' }), row.name)),
      },
      countColumn('commits', 'Commits', '', 'commits', gs, notes, (row) => row.commits),
      countColumn('prs_merged', 'PRs merged', '', 'prs', gs, notes, (row) => row.prs_merged),
      countColumn('participations', 'PRs reviewed', 'participations', 'reviews', gs, notes, (row) => row.participations),
      scope.mode === 'self' ? null : {
        key: 'people', label: 'People', title: 'Distinct people committing or reviewing', num: true,
        value: (row) => (isRestricted(row) ? null : row.people), cell: (row) => (isRestricted(row) ? restrictedCell() : fmtInt(row.people)),
      },
      { key: 'coverage', label: 'Code coverage', unit: '%', ...q('coverage_pct', 'pct') },
      { key: 'tests', label: 'Unit tests', unit: 'tests', ...q('unit_tests', 'int') },
      { key: 'pass', label: 'Pass rate', unit: '%', ...q('pass_pct', 'pct') },
    ],
  });
  return card('Repositories', {
    id: 'repos',
    tags: [h('span', { class: 'muted' }, `${fmtInt(scope.repos_active)} active / ${fmtInt(scope.repos_discovered)} discovered`), kindTag('cumulative')],
    controls: csvLink('repos', ctx.exportParams, 'the repository table'),
  }, table, notes.render());
}

// ---------------------------------------------------------------- the view

function monthInRange(st, meta) {
  if (!st.month || !meta.months.includes(st.month)) return false;
  return (!st.from || st.month >= st.from) && (!st.to || st.month <= st.to);
}

export const orgView = {
  title: 'Organisation and delivery',

  async load(st, meta) {
    const filters = filterParams(st);
    const scopeParams = { node: st.node || undefined, mode: st.mode || undefined, ...filters };
    const out = { tree: null, scope: null, scopeErr: null, month: null, monthErr: null };
    const wantMonth = monthInRange(st, meta);
    const [treeRes, scopeRes, monthRes] = await Promise.allSettled([
      api('/api/tree', filters),
      api('/api/scope', scopeParams),
      wantMonth ? api('/api/month', { ...scopeParams, month: st.month }) : Promise.resolve(null),
    ]);
    if (treeRes.status === 'rejected') throw treeRes.reason;
    out.tree = treeRes.value;
    if (scopeRes.status === 'fulfilled') out.scope = scopeRes.value;
    else out.scopeErr = scopeRes.reason;
    if (monthRes.status === 'fulfilled') out.month = monthRes.value;
    else out.monthErr = monthRes.reason;
    return out;
  },

  render(st, data, meta, env) {
    const selectedId = st.node || (meta.root ? meta.root.id : 0);
    data.tree = data.tree || [];
    const panel = renderTree(data.tree, selectedId, env.narrow);
    const main = h('div', { class: 'org-main' });
    const layout = h('div', { class: 'org' }, panel, main);

    if (!data.scope) {
      const node = data.tree.find((n) => n.id === selectedId);
      main.append(h('header', { class: 'scope-head' }, h('h1', { id: 'scope-title' }, node ? node.name : 'Selection')), errorBox(data.scopeErr));
      return layout;
    }

    const scope = data.scope;
    scope.monthly = scope.monthly || [];
    scope.repos = scope.repos || [];
    scope.compare = scope.compare || [];
    const gs = groupStates(scope);
    const self = scope.mode === 'self';
    const month = monthInRange(st, meta) && (data.month || data.monthErr) ? st.month : '';
    const ctx = { month, exportParams: { node: scope.node.id, mode: scope.mode, ...filterParams(st) } };

    const facts = h('dl', { class: 'facts inline' },
      h('div', { data: { fact: 'headcount' } }, h('dt', null, 'Headcount'), h('dd', null, `${fmtInt(scope.headcount)} ${scope.headcount === 1 ? 'person' : 'people'}`)),
      self || !scope.summary ? null : h('div', null, h('dt', null, 'Active'), h('dd', { title: 'Distinct people committing or reviewing in this selection' }, `${fmtInt(scope.summary.active_people || 0)} people`)),
      h('div', { data: { fact: 'repos' } }, h('dt', null, 'Repositories'), h('dd', null, `${fmtInt(scope.repos_active)} active / ${fmtInt(scope.repos_discovered)} discovered`)));

    main.append(h('header', { class: 'scope-head' },
      h('div', { class: 'scope-title' },
        h('h1', { id: 'scope-title' }, scope.node.name),
        h('p', { class: 'scope-sub' }, scope.node.title,
          ' ', chip(self ? (scope.node.descendants ? 'Own work' : 'Individual') : 'Team (subtree)', self ? 'Personal view: this person’s own activity' : 'Everyone below this person, plus their own work'),
          scope.node.in_totals ? null : [' ', stateChip('excluded')])),
      facts,
      // How membership is counted: available on demand (title and disclosure), never a paragraph on the screen.
      meta.membership_note ? h('details', { class: 'note membership', id: 'membership-note', data: { dk: 'membership' } },
        h('summary', { title: meta.membership_note, data: { fk: 'membership-note' } },
          h('span', { class: 'info-mark', 'aria-hidden': 'true' }, 'i'), 'Membership'),
        h('p', null, meta.membership_note)) : null));

    if (self && ['commits', 'prs', 'reviews'].every((k) => gs[k] === 'hidden')) {
      main.append(h('p', { class: 'empty', id: 'no-activity' }, 'No recorded activity for this selection'));
      return layout;
    }

    const summaryTags = [kindTag('cumulative'), h('span', { class: 'muted' }, `${fmtMonth(scope.period.from)} → ${fmtMonth(scope.period.to)}`)];
    main.append(card('Summary', { id: 'summary', tags: summaryTags }, self ? personalSummary(scope, gs) : teamSummary(scope)));

    const metrics = availableMetrics(scope, gs);
    const metric = metrics.find((m) => m.key === st.metric) || metrics.find((m) => m.key === 'net_per_pm') || metrics[0];
    if (metric) {
      main.append(trendSection(st, scope, metrics, metric, ctx));
      if (month) main.append(monthSection(st, scope, data, gs, ctx));
      if (!self) main.append(reportsSection(st, scope, data, metric, ctx));
    }
    main.append(compareSection(scope, gs));
    main.append(reposSection(st, scope, gs, ctx));
    if (scope.scope_note) {
      main.append(h('details', { class: 'note', data: { dk: 'loc-basis' } }, h('summary', null, 'Commit LOC basis'), h('p', null, scope.scope_note)));
    }
    return layout;
  },
};
