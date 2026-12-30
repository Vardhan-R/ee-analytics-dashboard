// Entry point: the persistent header (navigation, one scope/filter bar, data-through), the hash router
// and the render loop. Every filter and selection lives in the address, so a view survives a reload and
// can be shared as a link, e.g. #/org?node=12&mode=subtree&from=2026-01&to=2026-06&repos=3,4&metric=net_per_pm&month=2026-03

import {
  h, api, getState, setRouteHandler, navigate, hrefFor, filterParams, errorBox, fmtMonth, fmtDateTime, fmtInt,
  markScrollRegions, hideTip, isShown, floatTableHeads,
} from './lib.js';
import { disposeCharts } from './chart.js';
import { orgView } from './view-org.js';
import { prsView, initiativesView, sourcesView, outsideView } from './views.js';

const PRODUCT = 'Engineering activity analytics';
const RANK = { viewer: 1, people: 2, admin: 3 };

// usesScope: the organisation selection filters the view; usesFilters: period and repositories do.
const VIEW_DEFS = [
  { key: 'org', label: 'Organisation & delivery', view: orgView, role: 'viewer', usesScope: true, usesFilters: true },
  { key: 'prs', label: 'PR contributions', view: prsView, role: 'people', usesScope: true, usesFilters: true },
  { key: 'initiatives', label: 'Initiatives & quality', view: initiativesView, role: 'viewer', usesScope: false, usesFilters: true },
  { key: 'sources', label: 'Sources', view: sourcesView, role: 'viewer', usesScope: false, usesFilters: false },
  { key: 'outside', label: 'Outside contributors', view: outsideView, role: 'admin', usesScope: false, usesFilters: true },
];

const els = {
  main: document.getElementById('main'),
  navLinks: document.getElementById('nav-links'),
  navSelect: document.getElementById('nav-select'),
  dataThrough: document.getElementById('data-through'),
  filterbar: document.getElementById('filterbar'),
  runInfo: document.getElementById('run-info'),
  skip: document.getElementById('skip-link'),
  toMinimal: document.getElementById('to-minimal'),
};

const narrowQuery = window.matchMedia('(max-width: 900px)');
let meta = null;
let chrome = null;
let renderSeq = 0;
let lastRendered = { view: '', node: -1 };

// ---------------------------------------------------------------- header: navigation and filter bar

function visibleViews() {
  const rank = RANK[meta.role] || 0;
  return VIEW_DEFS.filter((v) => rank >= RANK[v.role]);
}

function buildChrome() {
  const views = visibleViews();
  const links = new Map();
  for (const v of views) {
    const a = h('a', { href: `#/${v.key}`, data: { view: v.key } }, v.label);
    links.set(v.key, a);
    els.navLinks.append(h('li', null, a));
    els.navSelect.append(h('option', { value: v.key }, v.label));
  }
  els.navSelect.addEventListener('change', () => navigate({ view: els.navSelect.value }));

  els.dataThrough.replaceChildren('Data through ', h('strong', null, fmtDateTime(meta.cutoff)));

  // Scope: breadcrumb of the selected person or subtree.
  const crumbs = h('ol', { class: 'crumbs' });
  const scope = h('nav', { class: 'fb-item fb-scope', 'aria-label': 'Selected scope' }, h('span', { class: 'fb-label' }, 'Scope'), crumbs);

  // Mode: the subtree (team) or the person's own work.
  const teamBtn = h('button', { type: 'button', id: 'mode-team', on: { click: () => navigate({ mode: '' }) } }, 'Team');
  const selfBtn = h('button', { type: 'button', id: 'mode-self', on: { click: () => navigate({ mode: 'self' }) } }, 'Own work');
  const mode = h('div', { class: 'fb-item seg', role: 'group', 'aria-label': 'Team or own work' }, teamBtn, selfBtn);

  // Period: inception → cutoff unless narrowed.
  const months = meta.months || [];
  const first = months[0] || '';
  const last = months[months.length - 1] || '';
  const option = (m, prefix) => h('option', { value: m }, prefix ? `${prefix} · ${fmtMonth(m)}` : fmtMonth(m));
  const from = h('select', { id: 'period-from', 'aria-label': 'Period start (month, UTC)' }, months.map((m) => option(m, m === first ? 'Inception' : '')));
  const to = h('select', { id: 'period-to', 'aria-label': 'Period end (month, UTC)' }, months.map((m) => option(m, m === last ? 'Cutoff' : '')));
  const applyPeriod = (changed) => {
    let a = from.value;
    let b = to.value;
    if (a > b) {
      if (changed === 'from') b = a;
      else a = b;
    }
    const st = getState();
    const keepMonth = st.month && st.month >= a && st.month <= b;
    navigate({ from: a === first ? '' : a, to: b === last ? '' : b, month: keepMonth ? st.month : '' });
  };
  from.addEventListener('change', () => applyPeriod('from'));
  to.addEventListener('change', () => applyPeriod('to'));
  const reset = h('button', { type: 'button', class: 'btn small', id: 'period-reset', title: 'Back to inception → cutoff', on: { click: () => navigate({ from: '', to: '', month: getState().month }) } }, 'Reset');
  const period = h('div', { class: 'fb-item fb-period', role: 'group', 'aria-label': 'Period' },
    h('label', { class: 'fb-label', for: 'period-from' }, 'Period'), from, h('span', { 'aria-hidden': 'true' }, '→'), to, reset);

  // Repositories: multi-select popover with a count chip, a search box, a select-all box and a scrolling list.
  // Each tick applies at once; with nothing ticked (after "deselect all") nothing is applied until a repository
  // is ticked again, so a reader can start from an empty selection.
  const repos = meta.repos || [];
  const count = h('span', { class: 'chip count', id: 'repo-count' });
  const boxes = repos.map((r) => {
    const input = h('input', { type: 'checkbox', value: r.id, id: `repo-opt-${r.id}` });
    const label = h('label', { class: 'check', for: input.id }, input, h('span', null, r.name),
      r.status && r.status !== 'ACTIVE' ? h('span', { class: 'muted' }, ` ${r.status.toLowerCase()}`) : null);
    return { repo: r, input, label, name: r.name.toLowerCase() };
  });
  const search = h('input', {
    type: 'search', id: 'repo-search', class: 'menu-search', placeholder: 'Search repositories', autocomplete: 'off',
    'aria-label': 'Search repositories', 'aria-controls': 'repo-list',
  });
  const allBox = h('input', { type: 'checkbox', id: 'repo-all' });
  const allText = h('span', null, 'Select all');
  const allCount = h('span', { class: 'muted' });
  const hint = h('p', { class: 'menu-hint', id: 'repo-hint', role: 'status', hidden: true }, 'Nothing selected: tick at least one repository.');
  const noMatch = h('p', { class: 'menu-hint', hidden: true }, 'No repository matches.');
  const shown = () => boxes.filter((b) => !b.label.hidden);
  const syncAll = () => {
    const vis = shown();
    const n = vis.filter((b) => b.input.checked).length;
    allBox.checked = vis.length > 0 && n === vis.length;
    allBox.indeterminate = n > 0 && n < vis.length;
    allBox.disabled = vis.length === 0;
    allText.textContent = search.value.trim() ? 'Select all matches' : 'Select all';
    allCount.textContent = ` ${fmtInt(n)} of ${fmtInt(vis.length)}`;
  };
  const apply = () => {
    syncAll();
    const picked = boxes.filter((b) => b.input.checked).map((b) => b.repo.id);
    hint.hidden = picked.length > 0;
    if (!picked.length) return;
    navigate({ repos: picked.length === repos.length ? [] : picked, repo: 0 });
  };
  for (const b of boxes) b.input.addEventListener('change', apply);
  allBox.addEventListener('change', () => {
    for (const b of shown()) b.input.checked = allBox.checked;
    apply();
  });
  search.addEventListener('input', () => {
    const q = search.value.trim().toLowerCase();
    for (const b of boxes) b.label.hidden = Boolean(q) && !b.name.includes(q);
    noMatch.hidden = shown().length > 0;
    syncAll();
  });
  const list = h('fieldset', { class: 'menu-list', id: 'repo-list' },
    h('legend', { class: 'sr-only' }, 'Filter by repository'), boxes.map((b) => b.label));
  const repoMenu = h('details', { class: 'fb-item menu', id: 'repo-filter' },
    h('summary', { id: 'repo-summary' }, h('span', { class: 'fb-label' }, 'Repositories'), count),
    h('div', { class: 'menu-panel menu-panel-repos' },
      search,
      h('label', { class: 'check check-all', for: allBox.id }, allBox, allText, allCount),
      hint, noMatch, list));
  const resetBoxes = () => {
    const picked = new Set(getState().repos);
    for (const b of boxes) b.input.checked = picked.size === 0 || picked.has(b.repo.id);
    hint.hidden = true;
    syncAll();
  };
  repoMenu.addEventListener('toggle', () => {
    if (repoMenu.open) {
      // Straight to the search box, unless the reader has already moved on.
      if (document.activeElement === repoMenu.querySelector('summary')) search.focus({ preventScroll: true });
      return;
    }
    // Closed with nothing ticked or a search typed: back to the applied selection, full list.
    search.value = '';
    for (const b of boxes) b.label.hidden = false;
    noMatch.hidden = true;
    resetBoxes();
  });
  document.addEventListener('click', (e) => {
    if (repoMenu.open && !repoMenu.contains(e.target)) repoMenu.open = false;
  });
  repoMenu.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && repoMenu.open) {
      if (e.target === search && search.value) {
        // The first Escape clears the search, the next one closes the menu.
        e.preventDefault();
        search.value = '';
        search.dispatchEvent(new Event('input'));
        return;
      }
      e.preventDefault();
      repoMenu.open = false;
      repoMenu.querySelector('summary').focus();
    }
  });

  const mtd = h('span', { class: 'fb-item badge badge-mtd', id: 'mtd-badge', hidden: true });
  const scopeNote = h('span', { class: 'fb-item muted', id: 'filter-note', hidden: true });

  els.filterbar.replaceChildren(scope, mode, period, repoMenu, mtd, scopeNote);
  els.filterbar.hidden = false;

  els.runInfo.replaceChildren(
    `Run ${meta.run_id} · metrics ${meta.version} · config ${meta.config_hash}`,
    meta.published_at ? ` · published ${fmtDateTime(meta.published_at)}` : '',
    ` · role ${meta.role}`);

  chrome = { links, crumbs, scope, mode, teamBtn, selfBtn, period, from, to, reset, first, last, repoMenu, boxes, count, resetBoxes, mtd, scopeNote };
}

function updateChrome(st, treeNodes) {
  const def = VIEW_DEFS.find((v) => v.key === st.view) || VIEW_DEFS[0];
  for (const [key, a] of chrome.links) {
    a.setAttribute('href', hrefFor({ view: key }));
    if (key === st.view) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  }
  if ([...els.navSelect.options].some((o) => o.value === st.view)) els.navSelect.value = st.view;
  document.title = `${def.label} · ${PRODUCT}`;

  // Breadcrumb from the hierarchy (root → selected).
  const byId = new Map((treeNodes || []).map((n) => [n.id, n]));
  const rootId = meta.root ? meta.root.id : 0;
  let node = byId.get(st.node || rootId) || null;
  const selected = node;
  const path = [];
  for (let guard = 0; node && guard < 64; guard += 1) {
    path.unshift(node);
    node = node.parent ? byId.get(node.parent) : null;
  }
  const target = def.usesScope ? st.view : 'org';
  chrome.crumbs.replaceChildren(...path.map((n, i) => {
    const isLast = i === path.length - 1;
    return h('li', null, isLast
      ? h('span', { 'aria-current': 'true', class: 'crumb-current' }, n.name)
      : h('a', { href: hrefFor({ view: target, node: n.id === rootId ? 0 : n.id, mode: '' }) }, n.name));
  }));
  chrome.scope.classList.toggle('is-inactive', !def.usesScope);

  // The minimal view opens on the same person or team.
  const q = new URLSearchParams();
  if (st.node && st.node !== rootId) q.set('node', String(st.node));
  if (st.mode === 'self') q.set('mode', 'self');
  els.toMinimal.setAttribute('href', `/${q.toString() ? `#${q}` : ''}`);

  const hasReports = Boolean(selected && selected.descendants > 0);
  // Own work is an individual view: it needs the people role.
  chrome.mode.hidden = st.view !== 'org' || !hasReports || (RANK[meta.role] || 0) < RANK.people;
  chrome.teamBtn.setAttribute('aria-pressed', st.mode === 'self' ? 'false' : 'true');
  chrome.selfBtn.setAttribute('aria-pressed', st.mode === 'self' ? 'true' : 'false');

  const from = st.from && meta.months.includes(st.from) ? st.from : chrome.first;
  const to = st.to && meta.months.includes(st.to) ? st.to : chrome.last;
  chrome.from.value = from;
  chrome.to.value = to;
  // aria-disabled, not disabled: a button that just did its job keeps keyboard focus instead of swallowing keys.
  chrome.reset.setAttribute('aria-disabled', from === chrome.first && to === chrome.last ? 'true' : 'false');
  chrome.period.classList.toggle('is-inactive', !def.usesFilters);

  const picked = new Set(st.repos);
  chrome.resetBoxes();
  const total = chrome.boxes.length;
  chrome.count.textContent = picked.size === 0 ? `All ${fmtInt(total)}` : `${fmtInt(picked.size)} of ${fmtInt(total)}`;
  chrome.repoMenu.classList.toggle('is-inactive', !def.usesFilters);

  const partial = meta.partial_month || '';
  const inRange = partial && partial >= from && partial <= to;
  chrome.mtd.hidden = !inRange || !def.usesFilters;
  if (inRange) {
    chrome.mtd.textContent = `${fmtMonth(partial)} month-to-date`;
    chrome.mtd.title = `Partial month: data through ${fmtDateTime(meta.cutoff)}`;
  }

  let note = '';
  if (!def.usesFilters) note = 'Filters do not apply to this view';
  else if (!def.usesScope) note = 'Scope does not apply to this view';
  chrome.scopeNote.textContent = note;
  chrome.scopeNote.hidden = !note;
}

// ---------------------------------------------------------------- render loop

function captureUi() {
  const active = document.activeElement;
  const saved = { fk: null, start: null, end: null, inMain: false, open: [], treeScroll: 0 };
  if (active && els.main.contains(active)) {
    saved.inMain = true;
    saved.fk = active.dataset ? active.dataset.fk || null : null;
    try {
      saved.start = active.selectionStart;
      saved.end = active.selectionEnd;
    } catch {
      saved.start = null;
    }
  }
  for (const d of els.main.querySelectorAll('details[data-dk]')) if (d.open) saved.open.push(d.dataset.dk);
  const scroller = document.getElementById('tree-scroll');
  if (scroller) saved.treeScroll = scroller.scrollTop;
  // Scroll positions inside table frames and other scroll boxes (data-sk), by a stable key.
  saved.scroll = new Map();
  for (const box of els.main.querySelectorAll('.table-wrap, [data-sk]')) {
    const key = scrollKey(box);
    if (key && (box.scrollTop || box.scrollLeft)) saved.scroll.set(key, [box.scrollTop, box.scrollLeft]);
  }
  return saved;
}

function scrollKey(box) {
  if (box.dataset.sk) return `sk:${box.dataset.sk}`;
  const table = box.querySelector(':scope > table[id]');
  return table ? `table:${table.id}` : '';
}

function restoreUi(saved, moved) {
  for (const d of els.main.querySelectorAll('details[data-dk]')) if (saved.open.includes(d.dataset.dk)) d.open = true;
  const scroller = document.getElementById('tree-scroll');
  if (scroller && saved.treeScroll) scroller.scrollTop = saved.treeScroll;
  if (!moved && saved.scroll && saved.scroll.size) {
    for (const box of els.main.querySelectorAll('.table-wrap, [data-sk]')) {
      const pos = saved.scroll.get(scrollKey(box));
      if (pos) [box.scrollTop, box.scrollLeft] = pos;
    }
  }
  if (!saved.inMain) return;
  let target = saved.fk ? els.main.querySelector(`[data-fk="${CSS.escape(saved.fk)}"]`) : null;
  if (target && !isShown(target)) target = null;
  if (!target) {
    target = els.main.querySelector('h1');
    if (target) target.setAttribute('tabindex', '-1');
  }
  if (!target) return;
  target.focus({ preventScroll: !moved });
  if (saved.start !== null && typeof target.setSelectionRange === 'function') {
    try {
      target.setSelectionRange(saved.start, saved.end);
    } catch {
      // not a text control
    }
  }
}

async function route() {
  const seq = ++renderSeq;
  const st = getState();
  const def = VIEW_DEFS.find((v) => v.key === st.view) || VIEW_DEFS[0];
  els.main.setAttribute('aria-busy', 'true');
  els.main.classList.add('is-loading');
  hideTip();

  let treeNodes = null;
  try {
    const [tree, data] = await Promise.all([
      api('/api/tree', filterParams(st)).catch(() => null),
      def.view.load(st, meta),
    ]);
    if (seq !== renderSeq) return;
    treeNodes = tree;
    const saved = captureUi();
    disposeCharts();
    const content = def.view.render(st, data, meta, { narrow: narrowQuery.matches });
    finish(st, treeNodes, content, saved);
  } catch (err) {
    if (seq !== renderSeq) return;
    if (!treeNodes) treeNodes = await api('/api/tree', filterParams(st)).catch(() => null);
    if (seq !== renderSeq) return;
    disposeCharts();
    const saved = captureUi();
    finish(st, treeNodes, h('div', { class: 'view' }, h('h1', { id: 'view-title' }, def.label), errorBox(err)), saved);
  }
}

function finish(st, treeNodes, content, saved) {
  const moved = lastRendered.view !== st.view || lastRendered.node !== st.node;
  updateChrome(st, treeNodes);
  els.main.replaceChildren(content);
  // Table frames are added before focus is restored: moving a table into its frame would drop focus inside it.
  floatTableHeads(els.main);
  // Modal sheets of the view (the bug list of an initiative) open once they are in the document.
  for (const d of els.main.querySelectorAll('dialog[data-modal]')) if (!d.open) d.showModal();
  els.main.dataset.view = st.view;
  els.main.dataset.route = window.location.hash; // what is on screen (the browser test waits for this)
  els.main.removeAttribute('aria-busy');
  els.main.classList.remove('is-loading');
  if (moved && lastRendered.view) window.scrollTo(0, 0);
  restoreUi(saved, moved);
  lastRendered = { view: st.view, node: st.node };
  markScrollRegions(els.main);
}

// ---------------------------------------------------------------- start

async function start() {
  els.skip.addEventListener('click', (e) => {
    e.preventDefault(); // "#main" is not a route
    els.main.focus();
  });
  try {
    meta = await api('/api/meta');
    meta.months = meta.months || [];
    meta.repos = meta.repos || [];
  } catch (err) {
    els.main.replaceChildren(h('div', { class: 'view' }, h('h1', null, PRODUCT), errorBox(err)));
    els.main.removeAttribute('aria-busy');
    return;
  }
  buildChrome();
  // The sticky organisation panel sits below the sticky header, whatever height the filter bar wraps to.
  const header = document.querySelector('.site-header');
  // The floating table heads sit just below it too: they follow when its height changes (the filter bar wraps).
  let headerH = 0;
  new ResizeObserver(() => {
    const height = Math.ceil(header.getBoundingClientRect().height);
    document.documentElement.style.setProperty('--header-h', `${height}px`);
    if (headerH && height !== headerH) floatTableHeads(els.main);
    headerH = height;
  }).observe(header);
  setRouteHandler(route);
  narrowQuery.addEventListener('change', route);
  let resizeTimer = 0;
  window.addEventListener('resize', () => {
    window.clearTimeout(resizeTimer);
    resizeTimer = window.setTimeout(() => {
      markScrollRegions(els.main);
      floatTableHeads(els.main);
    }, 150);
  });
  route();
}

start();
