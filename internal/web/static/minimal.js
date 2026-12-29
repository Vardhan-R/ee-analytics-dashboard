// Minimal view: one person or team at a time — four figures, one trend, the people directly below.
// It reads the same JSON API as the detailed view (/classic) and applies the same role restrictions, because
// those are enforced by the server. Pages are built with DOM APIs only (no HTML strings).

import {
  h, svg, api, isNA, isRestrictedNum, fmtInt, fmtRate, fmtDuration, fmtSignedPct, fmtMonth, monthAbbr, signTone, diffTone,
} from './lib.js';

const main = document.getElementById('m-main');
const through = document.getElementById('m-through');
const classicLink = document.getElementById('m-classic');

const PERIODS = [['all', 'All time'], ['6', 'Last 6 months'], ['3', 'Last 3 months']];

let meta = null;
let tree = [];

// ---------------------------------------------------------------- state in the address (#node=12&mode=self&period=6)

function readState() {
  const q = new URLSearchParams(window.location.hash.replace(/^#/, ''));
  const node = Number(q.get('node')) || 0;
  const mode = q.get('mode') === 'self' ? 'self' : '';
  const period = PERIODS.some(([k]) => k === q.get('period')) ? q.get('period') : 'all';
  return { node, mode, period };
}

function hashFor(st) {
  const q = new URLSearchParams();
  if (st.node) q.set('node', String(st.node));
  if (st.mode) q.set('mode', st.mode);
  if (st.period && st.period !== 'all') q.set('period', st.period);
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

function figure(label, value, note) {
  return h('div', { class: 'm-fig' },
    h('dt', null, label),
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
    figure('Net LOC per active person-month', numText(net, fmtRate, net && !isNA(net) ? signTone('net_per_pm', net.v) : ''),
      versusOrg(cmp.net_per_pm)),
    figure('PRs completed', countText(s.prs_completed), versusOrg(cmp.completed_per_active) || perActive),
    figure('PRs merged', countText(s.prs_merged), mergedShare),
    figure('Median PR cycle time', numText(r.cycle_median_seconds, fmtDuration), versusOrg(cmp.cycle_median_seconds)));
}

/** Net LOC per active person-month by month: one quiet bar chart, from the first month with activity. */
function trend(scope) {
  const months = scope.monthly || [];
  const first = months.findIndex((m) => m.person_months > 0);
  if (first < 0) return null;
  const rows = months.slice(first).map((m) => ({ m, num: (m.rates || {}).net_per_pm }));
  const values = rows.map((x) => (x.num && !isNA(x.num) && !isRestrictedNum(x.num) ? x.num.v : null));
  const hi = Math.max(0, ...values.filter((v) => v !== null));
  const lo = Math.min(0, ...values.filter((v) => v !== null));
  const span = hi - lo || 1;
  const width = 600;
  const step = width / rows.length;
  const barW = Math.min(step * 0.42, 26);
  const height = 100;
  const zero = (hi / span) * height;
  const bars = rows.map((x, i) => {
    const v = values[i];
    const label = `${fmtMonth(x.m.month)}: ${v === null ? 'no value' : `${fmtRate(v)} lines`}${x.m.partial ? ' (month to date)' : ''}`;
    if (v === null) return svg('g', null, svg('title', null, label));
    const top = v >= 0 ? zero - (v / span) * height : zero;
    const barH = Math.max(1, (Math.abs(v) / span) * height);
    const cls = `bar${v < 0 ? ' neg' : ''}${x.m.partial ? ' partial' : ''}`;
    return svg('rect', { class: cls, x: i * step + (step - barW) / 2, y: top, width: barW, height: barH }, svg('title', null, label));
  });
  const chart = svg('svg', { viewBox: `0 0 ${width} ${height}`, preserveAspectRatio: 'none', role: 'img', 'aria-label': 'Net LOC per active person-month by month' }, ...bars);
  // One label per bar; on narrow screens every other label is hidden (the year shows on January and the first bar).
  const labels = h('div', { class: 'm-months', css: { 'grid-template-columns': `repeat(${rows.length}, minmax(0, 1fr))` } },
    ...rows.map((x, i) => {
      const yy = i === 0 || x.m.month.endsWith('-01') ? ` ’${x.m.month.slice(2, 4)}` : '';
      const odd = (rows.length - 1 - i) % 2 === 1 ? 'm-odd' : null;
      return h('span', { class: odd, title: x.m.partial ? 'month to date' : null }, `${monthAbbr(x.m.month)}${yy}${x.m.partial ? '*' : ''}`);
    }));
  const partial = rows[rows.length - 1].m.partial ? h('p', { class: 'm-note' }, '* month to date') : null;
  return h('section', { class: 'm-section m-trend' },
    h('h2', { class: 'm-h' }, 'Net LOC per active person-month, by month'),
    chart, labels, partial);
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
  const n = Number(st.period);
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
    classicLink.href = `/classic#/org${id || st.mode ? `?${[id ? `node=${id}` : '', st.mode ? 'mode=self' : ''].filter(Boolean).join('&')}` : ''}`;
    document.title = `${scope.node.name} · Engineering activity`;
    main.replaceChildren(...heading(scope, st), controls(scope, st), figures(scope), ...[trend(scope), people(scope, st)].filter(Boolean));
  } catch (err) {
    main.replaceChildren(h('p', { class: 'm-muted' }, `Could not load the numbers: ${(err && err.message) || 'unexpected error'}.`));
  } finally {
    main.setAttribute('aria-busy', 'false');
  }
}

window.addEventListener('hashchange', render);
render();
