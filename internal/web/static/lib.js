// Shared building blocks of the dashboard: DOM construction, number formatting, the hash router,
// the JSON client, footnoted N/A values, tooltips and sortable tables.
//
// Every string that reaches the page goes through text nodes or attributes: names, titles, labels and
// reasons come from source systems and are never parsed as markup.

const SVG_NS = 'http://www.w3.org/2000/svg';

// ---------------------------------------------------------------- DOM construction

function applyAttrs(el, attrs) {
  if (!attrs) return;
  for (const [key, value] of Object.entries(attrs)) {
    if (value === null || value === undefined || value === false) continue;
    if (key === 'text') {
      el.textContent = String(value);
    } else if (key === 'on') {
      for (const [type, fn] of Object.entries(value)) el.addEventListener(type, fn);
    } else if (key === 'css') {
      // CSSOM writes are allowed by the content security policy; markup style attributes are not.
      for (const [prop, v] of Object.entries(value)) el.style.setProperty(prop, v);
    } else if (key === 'data') {
      for (const [name, v] of Object.entries(value)) {
        if (v !== null && v !== undefined && v !== false) el.dataset[name] = String(v);
      }
    } else if (value === true) {
      el.setAttribute(key, '');
    } else {
      el.setAttribute(key, String(value));
    }
  }
}

function appendAll(el, children) {
  for (const child of children) {
    if (child === null || child === undefined || child === false || child === '') continue;
    if (Array.isArray(child)) appendAll(el, child);
    else el.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return el;
}

/** h('td', {class: 'num'}, 'text', node, [more]) builds an HTML element. */
export function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  applyAttrs(el, attrs);
  return appendAll(el, children);
}

/** svg('rect', {x: 0}) builds an SVG element. */
export function svg(tag, attrs, ...children) {
  const el = document.createElementNS(SVG_NS, tag);
  applyAttrs(el, attrs);
  return appendAll(el, children);
}

/** Only http(s) links from source systems become clickable. */
export function safeUrl(url) {
  return typeof url === 'string' && /^https?:\/\//i.test(url) ? url : null;
}

export function externalLink(url, label) {
  const ok = safeUrl(url);
  if (!ok) return h('span', null, label);
  return h('a', { href: ok, rel: 'noopener noreferrer', target: '_blank' }, label);
}

/** True when an element is rendered: not display:none, not hidden, not inside a closed details element. */
export function isShown(el) {
  if (!el || !el.isConnected) return false;
  return typeof el.checkVisibility === 'function' ? el.checkVisibility() : el.getClientRects().length > 0;
}

let uid = 0;
export function nextId(prefix) {
  uid += 1;
  return `${prefix}-${uid}`;
}

// ---------------------------------------------------------------- formatting

const MINUS = '−';
const formatters = new Map();

function decimal(value, digits) {
  let f = formatters.get(digits);
  if (!f) {
    f = new Intl.NumberFormat('en-GB', { minimumFractionDigits: digits, maximumFractionDigits: digits });
    formatters.set(digits, f);
  }
  const rounded = Number(value.toFixed(digits));
  const text = f.format(Math.abs(rounded));
  return rounded < 0 ? MINUS + text : text;
}

/** Integer count with thousands separators; the sign is kept. */
export function fmtInt(value) {
  return decimal(value, 0);
}

/** Rate with precision that follows its magnitude (1.88, 21.1, 106.2, 1,234). */
export function fmtRate(value) {
  if (value === 0) return '0';
  const abs = Math.abs(value);
  return decimal(value, abs >= 1000 ? 0 : abs >= 10 ? 1 : 2);
}

export function fmtPct(value) {
  return `${decimal(value, 1)}%`;
}

/** Signed relative difference: +12.4%, −3.0%, 0.0%. Neutral: no better/worse meaning. */
export function fmtSignedPct(value) {
  const rounded = Number(value.toFixed(1));
  return `${rounded > 0 ? '+' : ''}${decimal(rounded, 1)}%`;
}

/** Seconds as a compact duration: 42s, 35m, 4h 35m, 2d 4h, 219d. */
export function fmtDuration(seconds) {
  let s = Math.round(Math.abs(seconds));
  const d = Math.floor(s / 86400);
  s -= d * 86400;
  const hrs = Math.floor(s / 3600);
  s -= hrs * 3600;
  const m = Math.floor(s / 60);
  s -= m * 60;
  let out;
  if (d >= 100) out = `${fmtInt(d)}d`;
  else if (d > 0) out = hrs ? `${d}d ${hrs}h` : `${d}d`;
  else if (hrs > 0) out = m ? `${hrs}h ${m}m` : `${hrs}h`;
  else if (m > 0) out = s && m < 10 ? `${m}m ${s}s` : `${m}m`;
  else out = `${s}s`;
  return seconds < 0 ? MINUS + out : out;
}

/** kind: int | rate | pct | duration | diff */
export function fmtValue(value, kind) {
  switch (kind) {
    case 'int': return fmtInt(value);
    case 'pct': return fmtPct(value);
    case 'duration': return fmtDuration(value);
    case 'diff': return fmtSignedPct(value);
    default: return fmtRate(value);
  }
}

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

/** '2026-03' → 'Mar 2026' */
export function fmtMonth(ym) {
  const m = /^(\d{4})-(\d{2})$/.exec(ym || '');
  return m ? `${MONTHS[Number(m[2]) - 1] || m[2]} ${m[1]}` : String(ym || '');
}

export function monthAbbr(ym) {
  return MONTHS[Number(String(ym).slice(5, 7)) - 1] || '';
}

function pad(n) {
  return String(n).padStart(2, '0');
}

/** ISO timestamp → 'YYYY-MM-DD' in UTC. */
export function fmtDate(iso) {
  const d = new Date(iso);
  if (!iso || Number.isNaN(d.getTime())) return '';
  return `${d.getUTCFullYear()}-${pad(d.getUTCMonth() + 1)}-${pad(d.getUTCDate())}`;
}

/** ISO timestamp → 'YYYY-MM-DD HH:MM UTC'. */
export function fmtDateTime(iso) {
  const d = new Date(iso);
  if (!iso || Number.isNaN(d.getTime())) return '';
  return `${fmtDate(iso)} ${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())} UTC`;
}

// ---------------------------------------------------------------- Num values and N/A footnotes

/** A Num is {v, n, na}; v === null means "not available", never zero. */
export function isNA(num) {
  return !num || num.v === null || num.v === undefined;
}

/** A measured count as a Num. */
export function count(value) {
  return { v: value, n: value };
}

export function na(reason) {
  return { v: null, n: 0, na: reason };
}

/** Collects the distinct N/A reasons of one table or section and prints them once, as visible footnotes. */
export class Notes {
  constructor() {
    this.reasons = [];
  }

  ref(reason) {
    const text = reason || 'not available';
    let i = this.reasons.indexOf(text);
    if (i < 0) {
      this.reasons.push(text);
      i = this.reasons.length - 1;
    }
    return i + 1;
  }

  render() {
    if (!this.reasons.length) return null;
    return h('ul', { class: 'notes', 'aria-label': 'Reasons for N/A' },
      this.reasons.map((text, i) => h('li', null, h('sup', null, String(i + 1)), ' N/A: ', text)));
  }
}

/** N/A with its reason: a title, a footnote marker (visible reason below the table) and screen-reader text. */
export function naNode(reason, notes) {
  const text = reason || 'not available';
  return h('span', { class: 'na', title: text },
    'N/A',
    notes ? h('sup', { 'aria-hidden': 'true' }, String(notes.ref(text))) : null,
    h('span', { class: 'sr-only' }, ` (${text})`));
}

export const RESTRICTED_REASON = 'restricted: needs the people role';

/** A value the API withheld from this role: neither a zero nor an N/A of the measure. */
export function restricted() {
  return { v: null, n: 0, na: RESTRICTED_REASON, restricted: true };
}

/** True for a withheld value, whether flagged here or sent as an N/A whose reason starts with "restricted". */
export function isRestrictedNum(num) {
  return Boolean(num) && (num.v === null || num.v === undefined) && (num.restricted === true || /^restricted\b/.test(num.na || ''));
}

/** The word "restricted" in place of a number, with the role it needs as its title. */
export function restrictedNode(reason) {
  const text = reason && reason !== 'restricted' ? reason : RESTRICTED_REASON;
  return h('span', { class: 'na restricted', title: text.replace(/^restricted:\s*/, 'Withheld for this role: ') }, 'restricted');
}

/** Renders a Num; opts.den adds the denominator as secondary text ("n = 49 bugs"). */
// ---------------------------------------------------------------- good / bad tone (used sparingly)

/** Measures whose sign carries meaning: positive net LOC reads green, negative red. */
const SIGNED = new Set(['net', 'net_per_pm']);

/** Direction of improvement for the comparison with the organisation. Measures not listed (LOC added or
 *  removed, revisions, review iterations, counts) carry no better/worse meaning and stay neutral. */
const BETTER = {
  net_per_pm: 'higher', commits_per_pm: 'higher', completed_per_active: 'higher', cycle_median_seconds: 'lower',
  reviews_per_active: 'higher', approvals_per_active: 'higher', comments_per_active: 'higher',
  coverage_pct: 'higher', pass_pct: 'higher', qa_automation_pct: 'higher',
  bugs_open: 'lower', bug_ongoing_running: 'lower', open_critical_high: 'lower', open_dependency: 'lower', secrets_exposed: 'lower',
};

/** Smallest relative difference (percent) that is coloured: smaller gaps stay neutral. */
const TONE_MIN_DIFF = 5;

/** 'good' | 'bad' | '' for the sign of a signed measure. */
export function signTone(key, value) {
  if (!SIGNED.has(key) || !Number.isFinite(value) || value === 0) return '';
  return value > 0 ? 'good' : 'bad';
}

/** 'good' | 'bad' | '' for a relative difference to the organisation. */
export function diffTone(key, pct) {
  const dir = BETTER[key];
  if (!dir || !Number.isFinite(pct) || Math.abs(pct) < TONE_MIN_DIFF) return '';
  return (pct > 0) === (dir === 'higher') ? 'good' : 'bad';
}

/** opts.tone: 'good' | 'bad' colours the value; opts.den adds the sample size. */
export function numNode(num, kind, notes, opts = {}) {
  if (isRestrictedNum(num)) return restrictedNode(num.na);
  if (isNA(num)) return naNode(num && num.na, notes);
  const out = h('span', { class: opts.tone ? `val ${opts.tone}` : 'val' }, fmtValue(num.v, kind));
  if (!opts.den) return out;
  return h('span', { class: 'val-den' }, out, ' ', h('span', { class: 'den' }, `n = ${fmtInt(num.n)}${opts.den === true ? '' : ` ${opts.den}`}`));
}

/** Short tag that tells cumulative period totals, monthly flows and as-of inventories apart. */
export function kindTag(kind, detail) {
  const titles = {
    cumulative: 'Cumulative: pooled over the selected period',
    'monthly flow': 'Monthly flow: one value per calendar month (UTC)',
    'as of': 'Inventory: state as of the stated instant, not a sum over the period',
  };
  return h('span', { class: 'tag', title: titles[kind] || kind }, detail ? `${kind} ${detail}` : kind);
}

export function chip(text, title, extraClass) {
  return h('span', { class: `chip${extraClass ? ` ${extraClass}` : ''}`, title }, text);
}

// ---------------------------------------------------------------- hash router

export const VIEWS = ['org', 'prs', 'initiatives', 'sources', 'outside'];

// Parameters that every view shares (the scope/filter bar) and the ones that belong to a single view.
const SHARED_KEYS = ['node', 'mode', 'from', 'to', 'repos', 'sort'];
const VIEW_KEYS = {
  org: ['metric', 'month', 'table', 'repo'],
  prs: ['membership', 'q', 'actor'],
  initiatives: ['trend', 'bugs', 'all'],
  sources: ['all'],
  outside: [],
};

function toInt(text) {
  const n = Number.parseInt(text || '', 10);
  return Number.isFinite(n) && n > 0 ? n : 0;
}

function toMonth(text) {
  return /^\d{4}-(0[1-9]|1[0-2])$/.test(text || '') ? text : '';
}

function parseSort(text) {
  const out = {};
  for (const part of (text || '').split(',')) {
    const [table, key, dir] = part.split('.');
    if (table && key && (dir === 'a' || dir === 'd')) out[table] = { key, dir: dir === 'a' ? 'ascending' : 'descending' };
  }
  return out;
}

/** Parses '#/org?node=12&mode=subtree&from=2026-01&repos=3,4&metric=net_per_pm&month=2026-03'. */
export function parseHash(hash) {
  const m = /^#\/([a-z]+)(?:\?(.*))?$/.exec(hash || '');
  const view = m && VIEWS.includes(m[1]) ? m[1] : 'org';
  const p = new URLSearchParams((m && m[2]) || '');
  const mode = p.get('mode');
  const repos = [...new Set((p.get('repos') || '').split(',').map(toInt).filter(Boolean))].sort((a, b) => a - b);
  return {
    view,
    node: toInt(p.get('node')),
    mode: mode === 'self' || mode === 'subtree' ? mode : '',
    from: toMonth(p.get('from')),
    to: toMonth(p.get('to')),
    repos,
    sort: parseSort(p.get('sort')),
    metric: (p.get('metric') || '').replace(/[^a-z_]/g, ''),
    month: toMonth(p.get('month')),
    table: p.get('table') === '1',
    repo: toInt(p.get('repo')),
    membership: p.get('membership') === 'outside' ? 'outside' : '',
    q: p.get('q') || '',
    actor: p.get('actor') || '',
    trend: p.get('trend') || '',
    bugs: p.get('bugs') || '',
    all: p.get('all') === '1',
  };
}

function encode(value) {
  return encodeURIComponent(value).replace(/%2C/g, ',').replace(/%3A/g, ':');
}

/** Serialises a state; defaults are left out so links stay short. */
export function buildHash(st) {
  const parts = [];
  const add = (key, value) => {
    if (value !== '' && value !== null && value !== undefined && value !== 0 && value !== false) parts.push(`${key}=${encode(String(value))}`);
  };
  const keys = [...SHARED_KEYS, ...(VIEW_KEYS[st.view] || [])];
  for (const key of keys) {
    if (key === 'repos') add('repos', [...(st.repos || [])].sort((a, b) => a - b).join(','));
    else if (key === 'sort') {
      add('sort', Object.entries(st.sort || {}).map(([table, s]) => `${table}.${s.key}.${s.dir === 'ascending' ? 'a' : 'd'}`).join(','));
    } else if (key === 'table' || key === 'all') add(key, st[key] ? '1' : '');
    else add(key, st[key]);
  }
  return `#/${st.view}${parts.length ? `?${parts.join('&')}` : ''}`;
}

let current = parseHash(window.location.hash);
let routeHandler = () => {};

export function getState() {
  return current;
}

export function setRouteHandler(fn) {
  routeHandler = fn;
}

function merged(patch) {
  const next = { ...current, ...patch };
  if (patch.node !== undefined && patch.node !== current.node && patch.mode === undefined) next.mode = '';
  if (patch.view !== undefined && patch.view !== current.view) next.sort = patch.sort || {};
  return next;
}

/** The link that applies a change to the current selection (usable as a real href). */
export function hrefFor(patch) {
  return buildHash(merged(patch));
}

/**
 * Applies a change. replace keeps the browser history flat (sorting, typing); silent updates the address
 * without re-rendering (the caller already updated the page in place).
 */
export function navigate(patch, opts = {}) {
  const hash = buildHash(merged(patch));
  if (hash === buildHash(current) && hash === window.location.hash) return;
  if (opts.replace || opts.silent) {
    window.history.replaceState(null, '', hash);
    current = parseHash(hash);
    if (!opts.silent) routeHandler();
  } else {
    window.location.hash = hash; // fires hashchange
  }
}

window.addEventListener('hashchange', () => {
  if (!/^#\//.test(window.location.hash) && window.location.hash !== '') return; // in-page anchors
  current = parseHash(window.location.hash);
  routeHandler();
});

/** Common filter parameters of every API call. */
export function filterParams(st) {
  return { from: st.from || undefined, to: st.to || undefined, repos: st.repos.length ? st.repos.join(',') : undefined };
}

export function queryString(params) {
  const parts = [];
  for (const [key, value] of Object.entries(params || {})) {
    if (value === undefined || value === null || value === '') continue;
    parts.push(`${key}=${encode(String(value))}`);
  }
  return parts.length ? `?${parts.join('&')}` : '';
}

// ---------------------------------------------------------------- JSON client

export class ApiError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

const cache = new Map();
const CACHE_LIMIT = 80;

/** GET a JSON endpoint; identical requests share one response for the life of the page. */
export function api(path, params) {
  const url = path + queryString(params);
  if (cache.has(url)) return cache.get(url);
  const request = fetch(url, { headers: { Accept: 'application/json' }, credentials: 'same-origin' }).then(async (res) => {
    let body = null;
    try {
      body = await res.json();
    } catch {
      body = null;
    }
    if (!res.ok) throw new ApiError(res.status, (body && body.error) || res.statusText || 'request failed');
    return body;
  }, () => {
    throw new ApiError(0, 'the server could not be reached');
  });
  request.catch(() => cache.delete(url));
  cache.set(url, request);
  if (cache.size > CACHE_LIMIT) cache.delete(cache.keys().next().value);
  return request;
}

/** Concise inline message for a failed request. */
export function errorBox(err, heading) {
  const status = err && err.status;
  const detail = (err && err.message) || 'unexpected error';
  let text;
  if (status === 403) text = `Restricted: ${detail || 'needs the people/admin role'}.`;
  else if (status === 503) text = 'No published metrics yet.';
  else if (status === 401) text = 'Sign-in required.';
  else if (status === 400) text = `This selection cannot be shown: ${detail}.`;
  else text = `Could not load this view: ${detail}.`;
  const box = h('div', { class: 'error', role: 'alert', data: { status: status || 0 } },
    heading ? h('strong', null, `${heading} — `) : null, text);
  if (status === 401) box.append(' ', h('a', { href: '/login' }, 'Sign in'));
  if (status === 400) box.append(' ', h('a', { href: `#/${current.view}` }, 'Reset filters'));
  return box;
}

// ---------------------------------------------------------------- tooltip

let tipEl = null;
let tipOwner = null;

function tipElement() {
  if (!tipEl) {
    tipEl = h('div', { class: 'tooltip', role: 'tooltip', id: 'tooltip', hidden: true });
    document.body.append(tipEl);
  }
  return tipEl;
}

export function hideTip() {
  if (tipEl) tipEl.hidden = true;
  tipOwner = null;
}

export function showTip(target, content) {
  const tip = tipElement();
  tip.replaceChildren(...[].concat(typeof content === 'function' ? content() : content));
  tip.hidden = false;
  tipOwner = target;
  const r = target.getBoundingClientRect();
  const t = tip.getBoundingClientRect();
  const margin = 6;
  let left = r.left + r.width / 2 - t.width / 2;
  left = Math.max(margin, Math.min(left, window.innerWidth - t.width - margin));
  let top = r.top - t.height - margin;
  if (top < margin) top = Math.min(r.bottom + margin, window.innerHeight - t.height - margin);
  tip.style.left = `${Math.round(left)}px`;
  tip.style.top = `${Math.round(top)}px`;
}

/** Shows the same details on hover and on keyboard focus; the tooltip never holds the only copy of a value. */
export function attachTip(target, content) {
  const show = () => showTip(target, content);
  const hide = () => {
    if (tipOwner === target) hideTip();
  };
  target.addEventListener('pointerenter', show);
  target.addEventListener('pointerleave', hide);
  target.addEventListener('focus', show);
  target.addEventListener('blur', hide);
}

document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape') hideTip();
});
window.addEventListener('scroll', hideTip, { passive: true, capture: true });

// ---------------------------------------------------------------- sortable tables

function compareValues(a, b) {
  if (typeof a === 'number' && typeof b === 'number') return a - b;
  return String(a).localeCompare(String(b), 'en', { numeric: true, sensitivity: 'base' });
}

/** Sorts a copy; rows without a value always go last. */
export function sortRows(rows, column, dir) {
  if (!column || !column.value || !dir) return rows;
  const sign = dir === 'ascending' ? 1 : -1;
  return rows
    .map((row, i) => ({ row, i, v: column.value(row) }))
    .sort((x, y) => {
      const xn = x.v === null || x.v === undefined || Number.isNaN(x.v);
      const yn = y.v === null || y.v === undefined || Number.isNaN(y.v);
      if (xn || yn) return xn === yn ? x.i - y.i : xn ? 1 : -1;
      return sign * compareValues(x.v, y.v) || x.i - y.i;
    })
    .map((x) => x.row);
}

function nextSort(column, state) {
  const first = column.num ? 'descending' : 'ascending';
  const second = column.num ? 'ascending' : 'descending';
  if (!state || state.key !== column.key) return { key: column.key, dir: first };
  if (state.dir === first) return { key: column.key, dir: second };
  return null; // third press restores the source order
}

/**
 * Builds a table inside its own horizontal scroll container.
 *
 * opt.id        short table id (sort state lives in the address as sort=<id>.<column>.<a|d>)
 * opt.label     accessible name
 * opt.columns   [{key, label, unit, num, head, group, title, help: {text, href}, value(row), cell(row), sortable}]
 * opt.rows      body rows (sortable) — or opt.groups: [{label, rows}] for grouped bodies
 * opt.top       rows pinned above the sortable rows; opt.foot: rows pinned in the footer (totals)
 * opt.rowKey    (row) => stable key; opt.rowClass: (row) => class
 * opt.detail    (row) => Node | null rendered as a full-width row under its row
 * opt.empty     text shown when there is no row at all
 */
export function buildTable(opt) {
  const columns = opt.columns.filter(Boolean);
  const sortState = (current.sort || {})[opt.id] || null;
  const sortColumn = sortState ? columns.find((c) => c.key === sortState.key && c.value) : null;

  const setSort = (column) => {
    const next = nextSort(column, sortColumn ? sortState : null);
    const sort = { ...(current.sort || {}) };
    if (next) sort[opt.id] = next;
    else delete sort[opt.id];
    navigate({ sort }, { replace: true });
  };

  const headCells = columns.map((c) => {
    const label = [c.label, c.unit ? h('span', { class: 'unit' }, c.unit) : null];
    const cls = `${c.num ? 'num' : ''}${c.cls ? ` ${c.cls}` : ''}`.trim() || null;
    // A column with c.help gets a "?" with its explanation; the explanation replaces the plain title.
    const help = c.help ? helpTip(c.help, c.label) : null;
    const title = help ? null : c.title;
    if (!c.value || c.sortable === false || opt.sortable === false) {
      return h('th', { scope: 'col', class: cls, title, data: { col: c.key } }, help ? h('span', { class: 'th-help' }, h('span', null, label), help) : label);
    }
    const dir = sortColumn && sortColumn.key === c.key ? sortState.dir : 'none';
    const mark = dir === 'ascending' ? '▲' : dir === 'descending' ? '▼' : '↕';
    const sort = h('button', { type: 'button', class: 'sort', data: { fk: `sort-${opt.id}-${c.key}` }, on: { click: () => setSort(c) } },
      h('span', { class: 'sort-label' }, label),
      h('span', { class: `sort-mark${dir === 'none' ? ' idle' : ''}`, 'aria-hidden': 'true' }, mark));
    return h('th', { scope: 'col', class: cls, 'aria-sort': dir, title, data: { col: c.key } },
      help ? h('span', { class: 'th-help' }, sort, help) : sort);
  });

  const thead = h('thead');
  if (columns.some((c) => c.group)) {
    const groupRow = h('tr', { class: 'col-groups' });
    let i = 0;
    while (i < columns.length) {
      const g = columns[i].group || '';
      let span = 1;
      while (i + span < columns.length && (columns[i + span].group || '') === g) span += 1;
      groupRow.append(g ? h('th', { colspan: span, scope: 'colgroup' }, g) : h('td', { colspan: span }));
      i += span;
    }
    thead.append(groupRow);
  }
  thead.append(h('tr', null, headCells));

  const renderRow = (row, extraClass) => {
    const key = opt.rowKey ? opt.rowKey(row) : undefined;
    const cls = [extraClass, opt.rowClass ? opt.rowClass(row) : ''].filter(Boolean).join(' ') || null;
    const tr = h('tr', { class: cls, data: { row: key } }, columns.map((c) => {
      const content = c.cell(row);
      const raw = c.value ? c.value(row) : undefined;
      const attrs = {
        class: `${c.num ? 'num' : ''}${c.cls ? ` ${c.cls}` : ''}`.trim() || null,
        data: { col: c.key, v: typeof raw === 'number' && Number.isFinite(raw) ? raw : undefined },
      };
      return c.head ? h('th', { scope: 'row', ...attrs }, content) : h('td', attrs, content);
    }));
    const detail = opt.detail ? opt.detail(row) : null;
    if (!detail) return [tr];
    // The detail box keeps the width of the visible scroll area, so wide content scrolls inside it.
    return [tr, h('tr', { class: 'detail-row' }, h('td', { colspan: columns.length }, h('div', { class: 'detail-box' }, detail)))];
  };

  const table = h('table', { class: `data${columns[0].head ? ' sticky-first' : ''}${opt.cls ? ` ${opt.cls}` : ''}`, id: `table-${opt.id}` },
    h('caption', { class: 'sr-only' }, opt.label), thead);

  const groups = opt.groups || [{ label: '', rows: opt.rows || [] }];
  let total = (opt.top || []).length + (opt.foot || []).length;
  let first = true;
  for (const group of groups) {
    const body = h('tbody');
    if (group.label) {
      body.append(h('tr', { class: 'group-row' }, h('th', { colspan: columns.length, scope: 'rowgroup' }, group.label)));
    }
    if (first) for (const row of opt.top || []) body.append(...renderRow(row, 'pinned'));
    first = false;
    for (const row of sortRows(group.rows, sortColumn, sortState && sortState.dir)) body.append(...renderRow(row));
    total += group.rows.length;
    table.append(body);
  }
  if ((opt.foot || []).length) {
    const foot = h('tfoot');
    for (const row of opt.foot) foot.append(...renderRow(row, 'total'));
    table.append(foot);
  }
  if (!total) {
    return h('p', { class: 'empty' }, opt.empty || 'No rows for this selection.');
  }
  return h('div', { class: 'table-wrap', role: 'region', 'aria-label': opt.label }, table);
}

/**
 * Scrollable table regions (sideways, or downwards for long tables) become keyboard-focusable only while they actually overflow, and each region
 * publishes its visible width (--wrap-w) for the detail boxes inside it.
 */
export function markScrollRegions(root) {
  for (const wrap of root.querySelectorAll('.table-wrap')) {
    wrap.style.setProperty('--wrap-w', `${wrap.clientWidth}px`);
    if (wrap.scrollWidth > wrap.clientWidth + 1 || wrap.scrollHeight > wrap.clientHeight + 1) wrap.setAttribute('tabindex', '0');
    else wrap.removeAttribute('tabindex');
  }
}

/** A small "CSV" link for a table the API can export under the same filters. */
export function csvLink(view, params, what) {
  return h('a', { class: 'csv', href: `/export.csv${queryString({ view, ...params })}`, download: '', 'aria-label': `Download ${what} as CSV` }, 'CSV');
}

/** Section card with a heading row: title, optional tags and controls. */
export function card(title, opts = {}, ...body) {
  const id = opts.id || nextId('sec');
  const level = opts.level || 'h2';
  return h('section', { class: `card${opts.cls ? ` ${opts.cls}` : ''}`, 'aria-labelledby': `${id}-h`, id },
    h('div', { class: 'card-head' },
      h(level, { id: `${id}-h` }, title),
      opts.tags || null,
      opts.controls ? h('div', { class: 'card-controls' }, opts.controls) : null),
    ...body);
}

// ---------------------------------------------------------------- "?" explanations of measures

let helpEl = null;
let helpOwner = null;
let helpPinned = false;
let helpTimer = 0;

function helpElement() {
  if (!helpEl) {
    helpEl = h('div', { class: 'helptip', id: 'helptip', role: 'tooltip', hidden: true });
    helpEl.addEventListener('pointerenter', () => window.clearTimeout(helpTimer));
    helpEl.addEventListener('pointerleave', () => { if (!helpPinned) scheduleHideHelp(); });
    helpEl.addEventListener('focusout', (e) => {
      if (!helpEl.contains(e.relatedTarget) && e.relatedTarget !== helpOwner) hideHelp();
    });
  }
  return helpEl;
}

export function hideHelp() {
  window.clearTimeout(helpTimer);
  if (helpOwner) helpOwner.setAttribute('aria-expanded', 'false');
  if (helpEl) helpEl.hidden = true;
  helpOwner = null;
  helpPinned = false;
}

function scheduleHideHelp() {
  window.clearTimeout(helpTimer);
  helpTimer = window.setTimeout(hideHelp, 180);
}

function placeHelp(button) {
  const tip = helpEl;
  const r = button.getBoundingClientRect();
  const t = tip.getBoundingClientRect();
  const margin = 8;
  let left = r.left + r.width / 2 - t.width / 2;
  left = Math.max(margin, Math.min(left, window.innerWidth - t.width - margin));
  let top = r.bottom + 6;
  if (top + t.height > window.innerHeight - margin) top = Math.max(margin, r.top - t.height - 6);
  tip.style.left = `${Math.round(left)}px`;
  tip.style.top = `${Math.round(top)}px`;
}

function showHelp(button, help, pinned) {
  window.clearTimeout(helpTimer);
  const tip = helpElement();
  if (helpOwner !== button) {
    if (helpOwner) helpOwner.setAttribute('aria-expanded', 'false');
    tip.replaceChildren(h('p', null, help.text),
      help.href ? h('a', { class: 'helptip-more', href: help.href, target: '_blank', rel: 'noopener' }, 'Learn more in Methodology', h('span', { 'aria-hidden': 'true' }, ' →')) : null);
    // Next to its button in the DOM, so Tab moves from the "?" into the link; fixed position escapes scroll boxes.
    button.after(tip);
    helpOwner = button;
  }
  helpPinned = helpPinned || pinned;
  button.setAttribute('aria-expanded', 'true');
  tip.hidden = false;
  placeHelp(button);
}

/**
 * A small "?" button for a measure: hover or focus shows a short explanation with a link to its
 * definition on the methodology page; a click or tap keeps it open; Escape or a click elsewhere closes it.
 * help: {text, href}; name: the measure's name (for the accessible label).
 */
export function helpTip(help, name) {
  if (!help) return null;
  const button = h('button', {
    type: 'button', class: 'help', 'aria-label': `About ${name || 'this measure'}`, 'aria-expanded': 'false', 'aria-controls': 'helptip',
    on: {
      pointerenter: (e) => { if (e.pointerType === 'mouse') showHelp(button, help, false); },
      pointerleave: (e) => { if (e.pointerType === 'mouse' && !helpPinned) scheduleHideHelp(); },
      focus: () => showHelp(button, help, false),
      blur: (e) => { if (!helpPinned && !(helpEl && helpEl.contains(e.relatedTarget))) scheduleHideHelp(); },
      click: (e) => {
        e.preventDefault();
        e.stopPropagation(); // not a sort button press or a row selection
        if (helpOwner === button && helpPinned) hideHelp();
        else showHelp(button, help, true);
      },
    },
  }, '?');
  button.helpData = help;
  button.helpName = name;
  return button;
}

document.addEventListener('keydown', (e) => {
  if (e.key !== 'Escape' || !helpOwner) return;
  const owner = helpOwner;
  const inside = helpEl && helpEl.contains(document.activeElement);
  hideHelp();
  // Only the explanation closes: not the dialog or menu around it.
  e.preventDefault();
  e.stopPropagation();
  if (inside) owner.focus({ preventScroll: true });
}, true);
document.addEventListener('pointerdown', (e) => {
  if (helpOwner && !helpOwner.contains(e.target) && !(helpEl && helpEl.contains(e.target))) hideHelp();
});
// Scrolling keeps an explanation next to its "?" while the "?" is in view.
window.addEventListener('scroll', (e) => {
  if (!helpOwner) return;
  if (helpEl && helpEl.contains(e.target)) return;
  const r = helpOwner.getBoundingClientRect();
  if (helpOwner.isConnected && r.bottom > 0 && r.top < window.innerHeight) placeHelp(helpOwner);
  else hideHelp();
}, { passive: true, capture: true });
window.addEventListener('resize', () => { if (helpOwner) hideHelp(); });

// ---------------------------------------------------------------- table heads that stay in view

const floats = [];

/**
 * Keeps the column names of long tables in view while the page scrolls. A table frame scrolls sideways, so its
 * own head cannot be sticky towards the page; instead a copy of the head sits in a CSS-sticky box just above the
 * frame, held below the (sticky) page header by the browser itself, so it never lags or springs while scrolling.
 * Script only switches the copy on and off when the table's top or bottom passes that line (IntersectionObserver),
 * keeps its column widths equal to the table's and follows the frame's sideways scroll. The copy is hidden from
 * assistive technology and the keyboard; its sort and "?" buttons work for pointer users. Tables in a modal sheet
 * (CSS sticky inside their own scrolling frame) and tables nested in a detail row are left alone.
 */
export function floatTableHeads(root) {
  for (const f of floats.splice(0)) f.destroy();
  const header = document.querySelector('.site-header');
  const line = header && getComputedStyle(header).position === 'sticky' ? Math.ceil(header.getBoundingClientRect().bottom) : 0;
  for (const table of root.querySelectorAll('table.data')) {
    const wrap = table.parentElement;
    if (!table.tHead || !wrap.classList.contains('table-wrap') || wrap.closest('dialog') || wrap.parentElement.closest('table')) continue;
    floats.push(floatHead(table, wrap, line));
  }
}

function floatHead(table, wrap, line) {
  const head = table.tHead;
  const colgroup = h('colgroup');
  const copy = h('table', { class: `${table.className} is-float` }, colgroup, head.cloneNode(true));
  const inner = h('div', { class: 'thead-float-inner' }, copy);
  const box = h('div', { class: 'thead-float', 'aria-hidden': 'true', hidden: true }, inner);
  box.style.top = `${line}px`;
  const top = h('div', { class: 'thead-mark' });
  const bottom = h('div', { class: 'thead-mark end' });
  const frame = wrap.parentElement.classList.contains('table-frame') ? wrap.parentElement : null;
  const host = frame || h('div', { class: 'table-frame' });
  if (!frame) {
    wrap.before(host);
    host.append(wrap);
  }
  host.prepend(top, box);
  host.append(bottom);

  // The copy's buttons stand in for the table's own: same order, no ids or focus keys, out of the tab order.
  const own = [...head.querySelectorAll('button')];
  [...copy.querySelectorAll('button')].forEach((b, i) => {
    const o = own[i];
    if (!o) return;
    if (o.classList.contains('help') && o.helpData) {
      const fresh = helpTip(o.helpData, o.helpName);
      fresh.tabIndex = -1;
      b.replaceWith(fresh);
      return;
    }
    b.removeAttribute('data-fk');
    b.tabIndex = -1;
    b.addEventListener('click', () => o.click());
  });
  for (const el of copy.querySelectorAll('[id]')) el.removeAttribute('id');

  const sync = () => {
    const cells = head.rows.length ? [...head.rows[head.rows.length - 1].cells] : [];
    copy.style.width = `${table.getBoundingClientRect().width}px`;
    colgroup.replaceChildren(...cells.map((c) => h('col', { css: { width: `${c.getBoundingClientRect().width}px` } })));
    inner.style.width = `${wrap.clientWidth}px`;
    inner.style.marginLeft = `${wrap.clientLeft}px`;
    inner.scrollLeft = wrap.scrollLeft;
    // The copy leaves before it would run past the table's last row.
    bottom.style.bottom = `${Math.ceil(head.getBoundingClientRect().height)}px`;
  };
  const onScroll = () => { inner.scrollLeft = wrap.scrollLeft; };
  wrap.addEventListener('scroll', onScroll, { passive: true });

  const update = () => {
    const stuck = top.getBoundingClientRect().top < line && bottom.getBoundingClientRect().top > line;
    if (stuck && box.hidden) sync();
    box.hidden = !stuck;
  };
  const io = new IntersectionObserver(update, { rootMargin: `${-line}px 0px 0px 0px`, threshold: [0, 1] });
  io.observe(top);
  io.observe(bottom);
  const ro = new ResizeObserver(() => sync());
  ro.observe(table);
  ro.observe(wrap);
  sync();
  update();

  return {
    destroy() {
      io.disconnect();
      ro.disconnect();
      wrap.removeEventListener('scroll', onScroll);
      box.remove();
      top.remove();
      bottom.remove();
    },
  };
}
