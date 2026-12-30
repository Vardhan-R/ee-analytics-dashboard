// Minimal view: one person or team at a time — four figures, one trend, the people directly below.
// It reads the same JSON API as the detailed view (/classic) and applies the same role restrictions, because
// those are enforced by the server. Pages are built with DOM APIs only (no HTML strings).

import {
  h, api, isNA, isRestrictedNum, fmtInt, fmtRate, fmtDuration, fmtSignedPct, signTone, diffTone, helpTip, hideTip, hideHelp,
} from './lib.js';
import { columnChart, disposeCharts } from './chart.js';
import { METRICS, METRIC_GROUPS, metricValue, groupStates, availableMetrics, helpFor } from './metrics.js';

const main = document.getElementById('m-main');
const through = document.getElementById('m-through');
const classicLink = document.getElementById('m-classic');

// Period key → months counted back from the cutoff month (inclusive); 'all' = inception to cutoff.
const PERIODS = [['all', 'All time'], ['5y', 'Last 5 years'], ['3y', 'Last 3 years'], ['1y', 'Last 1 year'], ['6m', 'Last 6 months']];
const PERIOD_MONTHS = { '5y': 60, '3y': 36, '1y': 12, '6m': 6 };
const DEFAULT_METRIC = 'net_per_pm';

let meta = null;
let tree = [];

// ---------------------------------------------------------------- state in the address (#node=12&mode=self&period=1y&metric=commits)

function readState() {
  const q = new URLSearchParams(window.location.hash.replace(/^#/, ''));
  const node = Number(q.get('node')) || 0;
  const mode = q.get('mode') === 'self' ? 'self' : '';
  const period = PERIODS.some(([k]) => k === q.get('period')) ? q.get('period') : 'all';
  const metric = METRICS.some((m) => m.key === q.get('metric')) ? q.get('metric') : '';
  return { node, mode, period, metric };
}

function hashFor(st) {
  const q = new URLSearchParams();
  if (st.node) q.set('node', String(st.node));
  if (st.mode) q.set('mode', st.mode);
  if (st.period && st.period !== 'all') q.set('period', st.period);
  if (st.metric && st.metric !== DEFAULT_METRIC) q.set('metric', st.metric);
  const s = q.toString();
  return s ? `#${s}` : '#';
}

function go(patch) {
  const next = { ...readState(), ...patch };
  window.location.hash = hashFor(next);
}

// ---------------------------------------------------------------- formatting

function naSpan(num) {
  const reason = (num && num.na) || 'not available';
  const text = isRestrictedNum(num) ? 'restricted' : '—';
  return h('span', { class: 'm-na', title: reason }, text, h('span', { class: 'sr-only' }, ` (${reason})`));
}

/** A rate object {v, n, na} rendered with fmt, optionally coloured. */
function numText(num, fmt, tone) {
  if (!num || isNA(num) || isRestrictedNum(num)) return naSpan(num);
  return h('span', { class: tone || null }, fmt(num.v));
}

function countText(value) {
  return value === null || value === undefined ? naSpan(null) : fmtInt(value);
}

/** "12% above the organisation", coloured only when the measure has a better direction and the gap is real. */
function versusOrg(row) {
  if (!row || !row.diff_pct || isNA(row.diff_pct) || row.diff_pct.v === 0) return null;
  const pct = row.diff_pct.v;
  return h('span', { class: diffTone(row.key, pct) || null }, `${fmtSignedPct(pct)} vs organisation`);
}

// ---------------------------------------------------------------- page parts

function heading(scope, st) {
  const node = scope.node;
  const crumbs = scope.breadcrumbs || [];
  const parent = crumbs.length > 1 ? crumbs[crumbs.length - 2] : null;
  const parts = [];
  if (parent) parts.push(h('p', { class: 'm-up' }, h('a', { class: 'm-link', href: hashFor({ ...st, node: parent.id, mode: '' }) }, `↑ ${parent.name}`)));
  parts.push(h('h1', { class: 'm-title' }, node.name));
  const sub = [node.title || ''];
  if (node.descendants > 0 && st.mode !== 'self') sub.push(`${fmtInt(scope.headcount)} people`);
  if (st.mode === 'self') sub.push('own work');
  parts.push(h('p', { class: 'm-sub' }, sub.filter(Boolean).join(' · ')));
  return parts;
}

function segmented(label, options, current, onPick) {
  return h('div', { class: 'm-seg', role: 'group', 'aria-label': label },
    ...options.map(([key, text]) => h('button', {
      type: 'button', 'aria-pressed': key === current ? 'true' : 'false', on: { click: () => onPick(key) },
    }, text)));
}

function search() {
  const listId = 'm-people-list';
  const list = h('datalist', { id: listId }, ...tree.map((n) => h('option', { value: n.name }, n.title || '')));
  const input = h('input', {
    type: 'search', placeholder: 'Find a person', list: listId, 'aria-label': 'Find a person',
    on: {
      change: () => {
        const q = input.value.trim().toLowerCase();
        const hit = tree.find((n) => n.name.toLowerCase() === q) || tree.find((n) => n.name.toLowerCase().includes(q));
        if (hit) go({ node: hit.id, mode: '' });
      },
    },
  });
  return h('label', { class: 'm-search' }, input, list);
}

function controls(scope, st) {
  const out = [];
  if (scope.node.descendants > 0) {
    out.push(segmented('Whose work', [['', 'Team'], ['self', 'Own work']], st.mode, (k) => go({ mode: k })));
  }
  out.push(segmented('Period', PERIODS, st.period, (k) => go({ period: k })));
  out.push(search());
  return h('div', { class: 'm-controls' }, ...out);
}

function figure(key, label, value, note) {
  return h('div', { class: 'm-fig' },
    h('dt', null, label, helpTip(helpFor(key), label)),
    h('dd', null, h('span', { class: 'm-num' }, value), note ? h('span', { class: 'm-note' }, note) : null));
}

function figures(scope) {
  const s = scope.summary || {};
  const r = s.rates || {};
  const cmp = {};
  for (const row of scope.compare || []) cmp[row.key] = row;
  const net = r.net_per_pm;
  const mergedShare = s.prs_completed ? `${Math.round((100 * s.prs_merged) / s.prs_completed)}% of completed` : null;
  const perActive = r.completed_per_active && !isNA(r.completed_per_active) ? `${fmtRate(r.completed_per_active.v)} per active person` : null;
  return h('dl', { class: 'm-figs' },
    figure('net_per_pm', 'Net LOC per active person-month', numText(net, fmtRate, net && !isNA(net) ? signTone('net_per_pm', net.v) : ''),
      versusOrg(cmp.net_per_pm)),
    figure('prs_completed', 'PRs completed', countText(s.prs_completed), versusOrg(cmp.completed_per_active) || perActive),
    figure('prs_merged', 'PRs merged', countText(s.prs_merged), mergedShare),
    figure('cycle_median_seconds', 'Median PR cycle time', numText(r.cycle_median_seconds, fmtDuration), versusOrg(cmp.cycle_median_seconds)));
}

/** True when a month has any recorded activity (commits, PRs, reviews or bugs). */
function active(m) {
  return Boolean(m.person_months || m.commits || m.prs_authored || m.prs_completed || m.participations || m.bugs_raised || m.bugs_resolved);
}

/**
 * One measure by month, chosen with the selector: a column chart with a y-axis, a calendar-aligned month axis
 * and a tooltip (month, year, exact value) per column. "All time" starts at the first month with activity of
 * this selection, not at the organisation's inception.
 */
function trend(scope, st) {
  const monthly = scope.monthly || [];
  const metrics = availableMetrics(scope, groupStates(scope));
  if (!monthly.length || !metrics.length) return null;
  const metric = metrics.find((m) => m.key === (st.metric || DEFAULT_METRIC)) || metrics.find((m) => m.key === DEFAULT_METRIC) || metrics[0];

  let first = 0;
  if (st.period === 'all') {
    first = monthly.findIndex((m) => m.restricted || active(m));
    if (first < 0) first = monthly.length - 1;
  }
  const rows = monthly.slice(first);

  const select = h('select', {
    id: 'm-metric', 'aria-label': 'Measure shown in the chart',
    on: { change: (e) => go({ metric: e.target.value === DEFAULT_METRIC ? '' : e.target.value }) },
  });
  for (const [groupKey, groupLabel] of METRIC_GROUPS) {
    const options = metrics.filter((m) => m.group === groupKey);
    if (options.length) select.append(h('optgroup', { label: groupLabel }, options.map((m) => h('option', { value: m.key }, m.label))));
  }
  select.value = metric.key;

  const head = h('div', { class: 'm-trend-head' },
    h('h2', { class: 'm-h', id: 'm-trend-h' }, 'By month'),
    h('label', { class: 'm-select' }, h('span', { class: 'sr-only' }, 'Measure'), select),
    helpTip(helpFor(metric.key), metric.label));
  const host = h('div', { class: 'm-chart' });
  columnChart(host, {
    months: rows.map((m) => ({ month: m.month, partial: m.partial })),
    series: [{ label: metric.label, values: rows.map((m) => metricValue(metric, m)), den: metric.den }],
    kind: metric.kind, unit: metric.unit, selected: '', onSelect: null, axis: 'calendar',
    label: `${metric.label} per month, ${metric.unit}`,
  });
  const empty = rows.every((m) => !m.restricted && !active(m)) ? h('p', { class: 'm-note' }, 'No recorded activity in this period.') : null;
  return h('section', { class: 'm-section m-trend', 'aria-labelledby': 'm-trend-h' }, head, host, empty);
}

function people(scope, st) {
  if (st.mode === 'self') return null;
  const rows = (scope.team || []).filter((row) => row.kind === 'report');
  if (!rows.length) return null;
  rows.sort((a, b) => a.node.name.localeCompare(b.node.name));
  const restricted = (row) => row.restricted === true || row.state === 'restricted';
  const body = rows.map((row) => {
    const r = row.rates || {};
    const name = h('td', null,
      h('a', { href: hashFor({ ...st, node: row.node.id, mode: '' }) }, row.node.name),
      h('span', { class: 'm-role' }, row.node.descendants > 0 ? `${row.node.title || ''} · ${fmtInt(row.node.descendants)} people` : (row.node.title || '')));
    if (restricted(row)) {
      const cell = () => h('td', null, naSpan({ v: null, na: 'restricted', restricted: true }));
      return h('tr', null, name, cell(), cell(), h('td', { class: 'm-hide-narrow' }, naSpan({ v: null, na: 'restricted', restricted: true })));
    }
    const net = r.net_per_pm;
    return h('tr', null, name,
      h('td', null, numText(net, fmtRate, net && !isNA(net) ? signTone('net_per_pm', net.v) : '')),
      h('td', null, countText(row.prs_completed)),
      h('td', { class: 'm-hide-narrow' }, numText(r.cycle_median_seconds, fmtDuration)));
  });
  return h('section', { class: 'm-section' },
    h('h2', { class: 'm-h' }, 'Directly below'),
    h('table', { class: 'm-people' },
      h('thead', null, h('tr', null,
        h('th', { scope: 'col' }, 'Name'),
        h('th', { scope: 'col' }, 'Net LOC / person-month'),
        h('th', { scope: 'col' }, 'PRs completed'),
        h('th', { scope: 'col', class: 'm-hide-narrow' }, 'Median cycle time'))),
      h('tbody', null, ...body)));
}

// ---------------------------------------------------------------- render

function periodParams(st) {
  if (st.period === 'all' || !meta || !meta.months || !meta.months.length) return {};
  const n = PERIOD_MONTHS[st.period];
  const months = meta.months;
  return { from: months[Math.max(0, months.length - n)], to: months[months.length - 1] };
}

async function render() {
  const st = readState();
  main.setAttribute('aria-busy', 'true');
  try {
    if (!meta) {
      [meta, tree] = await Promise.all([api('/api/meta'), api('/api/tree')]);
      tree = Array.isArray(tree) ? tree : [];
    }
    const scope = await api('/api/scope', { node: st.node || undefined, mode: st.mode || undefined, ...periodParams(st) });
    through.textContent = scope.period && scope.period.data_through ? `Data through ${scope.period.data_through}` : '';
    const id = scope.node && !scope.node.is_root ? scope.node.id : 0;
    const q = [id ? `node=${id}` : '', st.mode ? 'mode=self' : '', st.metric ? `metric=${st.metric}` : ''].filter(Boolean).join('&');
    classicLink.href = `/classic#/org${q ? `?${q}` : ''}`;
    document.title = `${scope.node.name} · Engineering activity`;
    hideTip();
    hideHelp();
    disposeCharts();
    // The chart measures its own width, so the page is in the document before the chart is drawn into it.
    main.replaceChildren(...heading(scope, st), controls(scope, st), figures(scope));
    for (const part of [trend(scope, st), people(scope, st)]) if (part) main.append(part);
  } catch (err) {
    main.replaceChildren(h('p', { class: 'm-muted' }, `Could not load the numbers: ${(err && err.message) || 'unexpected error'}.`));
  } finally {
    main.setAttribute('aria-busy', 'false');
  }
}

window.addEventListener('hashchange', render);
render();
