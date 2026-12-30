// PR contributions, initiatives and quality, sources, and outside contributors.

import {
  h, card, buildTable, Notes, numNode, naNode, isNA, count, na, fmtInt, fmtPct, fmtDuration, fmtMonth, fmtDate, fmtDateTime,
  kindTag, chip, csvLink, api, filterParams, navigate, errorBox, externalLink, helpTip,
} from './lib.js';
import { columnChart } from './chart.js';
import { helpFor } from './metrics.js';

function viewHead(title, ...sub) {
  return h('header', { class: 'scope-head' }, h('div', { class: 'scope-title' }, h('h1', { id: 'view-title' }, title), h('p', { class: 'scope-sub' }, sub)));
}

function periodText(period) {
  return `${fmtMonth(period.from)} → ${fmtMonth(period.to)}`;
}

function lower(text) {
  return String(text || '').toLowerCase().replace(/_/g, ' ');
}

/** "20 of 21" with the share as secondary text. */
function share(part, whole) {
  if (!whole) return `${fmtInt(part)} of 0`;
  return [`${fmtInt(part)} of ${fmtInt(whole)}`, ' ', h('span', { class: 'den' }, fmtPct((100 * part) / whole))];
}

// ---------------------------------------------------------------- PR contributions

const CLASS_LABEL = {
  SUBTREE: ['In scope', 'Mapped to a person of the selected subtree'],
  OUTSIDE: ['Verified outside', 'Mapped to a person outside the organisation subtree'],
  UNMATCHED: ['Unmatched', 'No organisation identity could be matched'],
  AMBIGUOUS: ['Ambiguous', 'More than one organisation identity matches'],
};

function classChip(cls) {
  const [text, title] = CLASS_LABEL[cls] || [lower(cls), ''];
  return chip(text, title, 'state');
}

/** The scan evidence of a PR, whatever the casing of the payload keys. */
function scanOf(pr) {
  const s = pr.scan;
  if (!s) return { status: 'NA', reason: 'no scan evidence collected' };
  return {
    status: s.status || s.Status || 'NA',
    reason: s.reason || s.Reason || 'no usable comparison',
    total: s.new_total !== undefined ? s.new_total : s.NewTotal,
    bySeverity: s.new_by_severity || s.NewBySeverity || {},
  };
}

const SEVERITY_ORDER = ['critical', 'very high', 'high', 'medium', 'low', 'very low', 'informational'];

function severityList(map) {
  const keys = Object.keys(map || {}).sort((a, b) => {
    const ia = SEVERITY_ORDER.indexOf(a.toLowerCase());
    const ib = SEVERITY_ORDER.indexOf(b.toLowerCase());
    return (ia < 0 ? 99 : ia) - (ib < 0 ? 99 : ib) || a.localeCompare(b);
  });
  return keys.map((k) => `${k} ${fmtInt(map[k])}`).join(', ');
}

function prDetail(contributor, data) {
  if (data.detailErr) return errorBox(data.detailErr);
  const rows = data.detail.rows || [];
  const notes = new Notes();
  const locCell = (value, row) => (value === null || value === undefined ? naNode(`line counts ${lower(row.loc_status)}`, notes) : fmtInt(value));
  const table = buildTable({
    id: 'prdetail', label: `Qualifying PRs of ${contributor.name}`, rows,
    rowKey: (row) => `${row.repo_id}-${row.number}`,
    empty: 'No qualifying PR in this selection.',
    columns: [
      { key: 'pr', label: 'Pull request', head: true, value: (row) => `${row.repo} ${String(row.number).padStart(8, '0')}`, cell: (row) => externalLink(row.url, `${row.repo} #${row.number}`) },
      { key: 'closed', label: 'Completed', unit: 'UTC', value: (row) => row.closed || '', cell: (row) => fmtDate(row.closed) },
      { key: 'target', label: 'Target branch', value: (row) => row.target, cell: (row) => String(row.target || '').replace(/^refs\/heads\//, '') },
      { key: 'added', label: 'LOC added', num: true, value: (row) => row.loc_added, cell: (row) => locCell(row.loc_added, row) },
      { key: 'removed', label: 'LOC removed', num: true, value: (row) => row.loc_removed, cell: (row) => locCell(row.loc_removed, row) },
      { key: 'locstatus', label: 'LOC status', value: (row) => row.loc_status, cell: (row) => lower(row.loc_status) },
      { key: 'commenters', label: 'Commenters', num: true, value: (row) => row.commenters, cell: (row) => (row.commenters === null || row.commenters === undefined ? naNode(`review history ${lower(row.review_status)}`, notes) : fmtInt(row.commenters)) },
      { key: 'mean', label: 'Review iterations', unit: 'mean per commenter', num: true, value: (row) => row.mean_iterations.v, cell: (row) => numNode(row.mean_iterations, 'rate', notes) },
      { key: 'max', label: 'Maximum iterations', num: true, value: (row) => row.max_iterations, cell: (row) => (row.max_iterations === null || row.max_iterations === undefined ? naNode(`review history ${lower(row.review_status)}`, notes) : fmtInt(row.max_iterations)) },
      { key: 'revs', label: 'Material revisions', num: true, value: (row) => row.material_revisions, cell: (row) => (row.material_revisions === null || row.material_revisions === undefined ? naNode(`review history ${lower(row.review_status)}`, notes) : fmtInt(row.material_revisions)) },
      {
        key: 'evidence', label: 'Feedback evidence', unit: 'rounds · threads · attribution',
        cell: (row) => {
          if (row.review_status !== 'COMPLETE') return naNode(`review history ${lower(row.review_status)}`, notes);
          if (!row.rounds || !row.rounds.length) return h('span', { class: 'muted' }, 'no comment thread');
          return h('ul', { class: 'evidence wrap' }, row.rounds.map((c) => h('li', null,
            h('span', { class: 'evidence-name' }, c.name), ' ',
            `${fmtInt(c.rounds)} ${c.rounds === 1 ? 'round' : 'rounds'} · ${fmtInt(c.threads)} ${c.threads === 1 ? 'thread' : 'threads'} · ${fmtInt(c.by_context)} by context, ${fmtInt(c.by_time)} by time`,
            c.ambiguous ? [' ', chip('ambiguous', 'Attribution of at least one thread to a revision is ambiguous', 'state')] : null)));
        },
      },
      {
        key: 'scan', label: 'New scan findings', value: (row) => { const s = scanOf(row); return s.status === 'COMPARED' ? s.total : null; },
        cell: (row) => {
          const s = scanOf(row);
          if (s.status !== 'COMPARED') return naNode(s.reason, notes);
          const detail = severityList(s.bySeverity);
          return `${fmtInt(s.total || 0)} new${detail ? ` (${detail})` : ''}`;
        },
      },
    ],
  });
  return h('div', { class: 'drill', id: 'pr-detail' },
    h('h3', { class: 'sub-head' }, `Qualifying PRs of ${contributor.name}`, ' ', h('span', { class: 'muted' }, `${fmtInt(rows.length)} PRs`)),
    table, notes.render());
}

export const prsView = {
  title: 'PR contributions',

  async load(st) {
    const filters = filterParams(st);
    const out = { list: null, detail: null, detailErr: null };
    const [listRes, detailRes] = await Promise.allSettled([
      api('/api/prs', { node: st.node || undefined, membership: st.membership || undefined, ...filters }),
      st.actor ? api('/api/pr-detail', { actor: st.actor, ...filters }) : Promise.resolve(null),
    ]);
    if (listRes.status === 'rejected') throw listRes.reason;
    out.list = listRes.value;
    if (detailRes.status === 'fulfilled') out.detail = detailRes.value;
    else out.detailErr = detailRes.reason;
    return out;
  },

  render(st, data, meta) {
    const list = data.list;
    const outside = list.membership === 'outside';
    const notes = new Notes();
    const locNum = (row, value) => (row.qual_prs > 0 && row.loc_measured === 0 ? na('no qualifying PR of this contributor has line counts') : { v: value, n: row.loc_measured });
    const loc = (key, label, get) => ({
      key, label, unit: 'lines', num: true,
      value: (row) => { const num = locNum(row, get(row)); return isNA(num) ? null : num.v; },
      cell: (row) => numNode(locNum(row, get(row)), 'int', notes),
    });
    const total = list.total || {};
    const pooled = total.rates || {};
    const foot = list.rows.length > 1 && list.total ? [{
      total: true, name: 'All contributors', title: 'pooled', qual_prs: total.qual_prs, loc_added: total.qual_added, loc_removed: total.qual_removed,
      loc_net: total.qual_added - total.qual_removed, loc_measured: total.qual_loc_measured, review_known: total.qual_review_known,
      avg_review_iterations: pooled.avg_review_iterations || na('not available'), avg_max_review_iterations: pooled.avg_max_review_iterations || na('not available'),
    }] : [];

    const table = buildTable({
      id: 'prs', label: 'PR contributions by employee', rows: list.rows, foot,
      rowKey: (row) => (row.total ? 'total' : row.actor_key),
      rowClass: (row) => (row.actor_key && row.actor_key === st.actor ? 'is-open' : ''),
      detail: (row) => (row.actor_key && row.actor_key === st.actor && (data.detail || data.detailErr) ? prDetail(row, data) : null),
      empty: outside ? 'No outside or unmatched contributor has a qualifying PR in this selection.' : 'No qualifying PR in this selection.',
      columns: [
        {
          key: 'name', label: 'Employee', head: true, cls: 'name-col', value: (row) => row.name,
          cell: (row) => {
            if (row.total) return h('span', { class: 'row-name' }, row.name, h('span', { class: 'row-sub' }, 'pooled over PRs'));
            const open = row.actor_key === st.actor;
            return [
              h('button', {
                type: 'button', class: 'link expander', 'aria-expanded': open ? 'true' : 'false', title: 'Qualifying PRs and feedback evidence',
                data: { fk: `actor-${row.actor_key}` }, on: { click: () => navigate({ actor: open ? '' : row.actor_key }, { replace: true }) },
              }, h('span', { class: 'chev', 'aria-hidden': 'true' }), row.name),
              row.class && row.class !== 'SUBTREE' ? [' ', classChip(row.class)] : null,
            ];
          },
        },
        { key: 'title', label: 'Title', value: (row) => (row.total ? null : row.title), cell: (row) => (row.total ? '' : row.title || '—') },
        { key: 'qual_prs', label: 'Qualifying completed PRs', num: true, value: (row) => row.qual_prs, cell: (row) => fmtInt(row.qual_prs) },
        loc('loc_added', 'PR LOC added', (row) => row.loc_added),
        loc('loc_removed', 'PR LOC removed', (row) => row.loc_removed),
        loc('loc_net', 'PR LOC net', (row) => row.loc_net),
        { key: 'avg', label: 'Average review iterations', unit: 'rounds', num: true, value: (row) => row.avg_review_iterations.v, cell: (row) => numNode(row.avg_review_iterations, 'rate', notes) },
        { key: 'avgmax', label: 'Average maximum review iterations', unit: 'rounds', num: true, value: (row) => row.avg_max_review_iterations.v, cell: (row) => numNode(row.avg_max_review_iterations, 'rate', notes) },
        { key: 'known', label: 'PRs with review history', unit: 'sample of qualifying', num: true, value: (row) => row.review_known, cell: (row) => `${fmtInt(row.review_known)} of ${fmtInt(row.qual_prs)}` },
        { key: 'cover', label: 'LOC coverage', unit: 'PRs with line counts', num: true, value: (row) => (row.qual_prs ? row.loc_measured / row.qual_prs : null), cell: (row) => share(row.loc_measured, row.qual_prs) },
      ],
    });

    const status = h('span', { class: 'muted', role: 'status', id: 'pr-count' });
    const applySearch = (text) => {
      const q = text.trim().toLowerCase();
      let shown = 0;
      const main = table.querySelector('#table-prs');
      let visible = true;
      for (const tbody of main ? main.tBodies : []) {
        for (const tr of tbody.rows) {
          if (tr.dataset.row) {
            const row = list.rows.find((r) => r.actor_key === tr.dataset.row);
            visible = !q || Boolean(row && `${row.name} ${row.title || ''}`.toLowerCase().includes(q));
            if (visible) shown += 1;
          }
          tr.hidden = !visible; // a detail row follows its contributor
        }
      }
      status.textContent = q ? `${fmtInt(shown)} of ${fmtInt(list.rows.length)} contributors` : `${fmtInt(list.rows.length)} contributors`;
    };
    const search = h('input', {
      type: 'search', id: 'pr-search', placeholder: 'Search employee or title', autocomplete: 'off', 'aria-label': 'Search contributors by name or title',
      data: { fk: 'pr-search' },
      on: { input: (e) => { applySearch(e.target.value); navigate({ q: e.target.value }, { silent: true }); } },
    });
    search.value = st.q;
    applySearch(st.q);

    const controls = [];
    if (meta.role === 'admin') {
      controls.push(h('div', { class: 'seg', role: 'group', 'aria-label': 'Membership' },
        h('button', { type: 'button', 'aria-pressed': outside ? 'false' : 'true', data: { fk: 'membership-subtree' }, on: { click: () => navigate({ membership: '', actor: '' }) } }, 'Subtree'),
        h('button', { type: 'button', 'aria-pressed': outside ? 'true' : 'false', data: { fk: 'membership-outside' }, on: { click: () => navigate({ membership: 'outside', actor: '' }) } }, 'Outside or unmatched')));
    }
    controls.push(search, status);
    if (!outside) controls.push(csvLink('prs', { node: st.node || undefined, ...filterParams(st) }, 'PR contributions'));

    return h('div', { class: 'view' },
      viewHead('PR contributions',
        outside ? 'Outside and unmatched contributors' : ['Subtree of ', h('strong', null, list.node.name)],
        ' ', kindTag('cumulative'), ' ', h('span', { class: 'muted' }, periodText(list.period))),
      card('Qualifying PRs by creator', { id: 'prs', controls },
        h('p', { class: 'basis', id: 'pr-basis' }, h('strong', null, 'Basis: '), list.basis),
        table, notes.render()));
  },
};

// ---------------------------------------------------------------- initiatives and quality

const MAPPING = {
  APPROVED: ['approved', 'Status mapping approved: running-time durations are reported'],
  PROPOSED: ['proposed', 'Status mapping proposed, not yet approved: running-time durations are incomplete'],
  NONE: ['none', 'No status mapping: running-time durations are incomplete'],
};

function breakdown(map) {
  const parts = Object.entries(map || {}).map(([k, v]) => `${k}: ${fmtInt(v)}`);
  return parts.length ? parts.join(' · ') : null;
}

function bugColumns(notes, onBugs, openScope) {
  const s = (row) => row.summary;
  const int = (key, label, group, title, extra) => ({
    key, label, group, title, help: helpFor(key), num: true, value: (row) => s(row)[key],
    cell: (row) => { const t = extra ? extra(s(row)) : null; return t ? h('span', { title: t }, fmtInt(s(row)[key])) : fmtInt(s(row)[key]); },
  });
  const dur = (key, label, group, title) => ({
    key, label, group, title, help: helpFor(key), unit: 'time · n = bugs', num: true, value: (row) => (isNA(s(row)[key]) ? null : s(row)[key].v),
    cell: (row) => numNode(s(row)[key], 'duration', notes, { den: true }),
  });
  const known = (key, knownKey, label, group, title) => ({
    key, label, group, title, help: helpFor(key), unit: 'of known', num: true, value: (row) => s(row)[key],
    cell: (row) => (s(row)[knownKey] ? `${fmtInt(s(row)[key])} of ${fmtInt(s(row)[knownKey])}` : naNode('field not known for any eligible bug', notes)),
  });
  return [
    {
      key: 'name', label: 'Initiative or team', head: true, value: (row) => row.label,
      cell: (row) => h('span', { class: 'row-name' },
        h('button', {
          type: 'button', class: 'link expander', 'aria-haspopup': 'dialog', 'aria-expanded': openScope === row.scope ? 'true' : 'false', title: 'List the bugs',
          data: { fk: `bugs-${row.scope}` }, on: { click: () => onBugs(openScope === row.scope ? '' : row.scope) },
        }, h('span', { class: 'chev', 'aria-hidden': 'true' }), row.label),
        row.sub ? h('span', { class: 'row-sub' }, row.sub) : null,
        row.mapping ? h('span', { class: 'row-state', data: { mapping: row.mapping } }, chip(row.mapping, row.mappingTitle, 'state')) : null),
    },
    int('raw', 'Raw', 'Bugs as of cutoff', 'Every bug of the set, deduplicated'),
    int('eligible_resolved', 'Eligible resolved', 'Bugs as of cutoff'),
    int('eligible_unresolved', 'Eligible unresolved', 'Bugs as of cutoff'),
    int('excluded', 'Excluded', 'Bugs as of cutoff', 'Excluded by resolution or status', (x) => breakdown(x.excluded_by)),
    int('incomplete', 'Incomplete', 'Bugs as of cutoff', 'Eligible, but the duration is not trustworthy', (x) => breakdown(x.incomplete_by)),
    int('open_at_cutoff', 'Open at cutoff', 'Bugs as of cutoff', 'Eligible unresolved, including bugs older than the period'),
    dur('resolved_mean_running_seconds', 'Avg resolved, running', 'Durations with denominators', 'Average development-side (running) time of eligible bugs resolved in the period'),
    dur('ongoing_mean_running_seconds', 'Avg ongoing, running', 'Durations with denominators', 'Average running time accrued to the cutoff by eligible unresolved bugs'),
    dur('median_elapsed_seconds', 'Median elapsed', 'Durations with denominators', 'Median creation-to-resolution time of eligible bugs resolved in the period'),
    int('raised', 'Raised', 'In period'),
    int('resolved', 'Resolved', 'In period'),
    known('reopened', 'reopen_known', 'Reopened', 'Known-field counts', 'Eligible bugs reopened at least once, of those with a complete history'),
    known('qa_detected', 'qa_known', 'QA-detected', 'Known-field counts', 'Eligible bugs found by QA automation, of those where the field is known'),
  ];
}

/**
 * The bugs of one initiative or team, in a modal sheet over the page: it opens where the reader is, keeps its
 * title, counts and Close button in view while the list scrolls (the column names stick too), and closes with
 * Close, Escape or a click outside. Focus returns to the row that opened it. The selection stays in the address
 * (bugs=…), so the open list survives a reload and can be shared.
 */
function bugList(st, data, label) {
  const dialog = h('dialog', { class: 'sheet', id: 'bug-list', 'aria-labelledby': 'bug-list-h', data: { modal: '1' } });
  const close = () => dialog.close();
  dialog.addEventListener('close', () => {
    if (!dialog.isConnected) return; // replaced by a re-render, not closed by the reader
    const opener = document.querySelector(`[data-fk="bugs-${CSS.escape(st.bugs)}"]`);
    if (opener) opener.focus({ preventScroll: true });
    navigate({ bugs: '', all: false }, { replace: true });
  });
  // A click on the backdrop lands on the dialog element itself (the frame fills the dialog box).
  dialog.addEventListener('click', (e) => { if (e.target === dialog) close(); });

  const closeBtn = h('button', {
    type: 'button', class: 'btn sheet-close', autofocus: true, title: 'Close (Esc)', data: { fk: 'bugs-close' }, on: { click: close },
  }, h('span', { 'aria-hidden': 'true' }, '✕ '), 'Close');
  const title = h('h2', { id: 'bug-list-h' }, `Bugs · ${label}`);

  let sub = null;
  let more = null;
  let body;
  if (data.bugsErr) {
    body = errorBox(data.bugsErr);
  } else {
    const { rows, total } = data.bugs;
    const notes = new Notes();
    const seconds = (key) => ({
      num: true, value: (row) => row[key],
      cell: (row) => (row[key] === null || row[key] === undefined ? naNode(row.incomplete_reason || 'duration not available', notes) : fmtDuration(row[key])),
    });
    const table = buildTable({
      id: 'bugs', label: `Bugs of ${label}`, rows, rowKey: (row) => row.key, empty: 'No bug in this set.',
      columns: [
        { key: 'key', label: 'Bug', head: true, value: (row) => row.key, cell: (row) => externalLink(row.url, row.key) },
        { key: 'state', label: 'State', value: (row) => row.state, cell: (row) => lower(row.state) },
        { key: 'status', label: 'Status', value: (row) => row.status, cell: (row) => row.status },
        { key: 'priority', label: 'Priority', value: (row) => row.priority, cell: (row) => row.priority || '—' },
        { key: 'created', label: 'Created', unit: 'UTC', value: (row) => row.created, cell: (row) => fmtDate(row.created) },
        { key: 'resolved', label: 'Resolved', unit: 'UTC', value: (row) => row.resolved_at || null, cell: (row) => (row.resolved_at ? fmtDate(row.resolved_at) : '—') },
        { key: 'eligible', label: 'Eligibility', value: (row) => (row.eligible ? 'eligible' : `excluded ${row.exclusion || ''}`), cell: (row) => (row.eligible ? 'eligible' : `excluded · ${row.exclusion || 'no reason recorded'}`) },
        { key: 'complete', label: 'Duration data', value: (row) => (row.complete ? 'complete' : `incomplete ${row.incomplete_reason || ''}`), cell: (row) => (row.complete ? 'complete' : `incomplete · ${row.incomplete_reason || 'no reason recorded'}`) },
        { key: 'running', label: 'Running time', ...seconds('running_seconds') },
        { key: 'elapsed', label: 'Elapsed', ...seconds('elapsed_seconds') },
        { key: 'reopens', label: 'Reopens', num: true, value: (row) => row.reopens, cell: (row) => (row.reopens === null || row.reopens === undefined ? naNode('history incomplete', notes) : fmtInt(row.reopens)) },
        { key: 'qa', label: 'QA-detected', value: (row) => (row.qa_detected === null || row.qa_detected === undefined ? null : row.qa_detected ? 'yes' : 'no'), cell: (row) => (row.qa_detected === null || row.qa_detected === undefined ? naNode('field not known', notes) : row.qa_detected ? 'yes' : 'no') },
        { key: 'modules', label: 'Modules', value: (row) => (row.modules || []).join(', '), cell: (row) => (row.modules || []).join(', ') || '—' },
      ],
    });
    sub = h('p', { class: 'sheet-sub' }, `${fmtInt(rows.length)} of ${fmtInt(total)}, newest first`, ' ', kindTag('as of', 'cutoff'));
    more = rows.length < total
      ? h('button', { type: 'button', class: 'btn small', data: { fk: 'bugs-all' }, on: { click: () => navigate({ all: true }, { replace: true }) } }, `Show all ${fmtInt(total)}`)
      : null;
    body = [table, notes.render()];
  }
  dialog.append(h('div', { class: 'sheet-frame' },
    h('header', { class: 'sheet-head' }, h('div', { class: 'sheet-title' }, title, sub), h('div', { class: 'sheet-controls' }, more, closeBtn)),
    h('div', { class: 'sheet-body' }, body)));
  return dialog;
}

function qaTable(view) {
  const notes = new Notes();
  const q = (row) => row.qa;
  const int = (key, label, title) => ({ key, label, title, num: true, value: (row) => q(row)[key], cell: (row) => fmtInt(q(row)[key]) });
  return [buildTable({
    id: 'qa', label: 'Mapped teams and QA suites',
    rows: view.teams, foot: [{ key: 'ALL', name: 'All suites', all: true, qa: view.qa_all, modules: [] }],
    rowKey: (row) => row.key, empty: 'No team is mapped.',
    columns: [
      {
        key: 'team', label: 'Team', head: true, value: (row) => row.key,
        cell: (row) => h('span', { class: 'row-name' }, row.all ? row.name : `${row.key} · ${row.name}`, row.lead ? h('span', { class: 'row-sub' }, `lead ${row.lead}`) : null),
      },
      { key: 'modules', label: 'Modules', value: (row) => (row.modules || []).join(', '), cell: (row) => (row.all ? 'whole inventory' : (row.modules || []).join(', ') || '—') },
      int('active', 'Active', 'Distinct active test cases'),
      int('ui', 'UI', 'UI automated'),
      int('api', 'API', 'API automated'),
      int('pending', 'Pending', 'Pending automation'),
      int('not_feasible', 'Not feasible'),
      int('unset', 'Unset', 'No automation state set'),
      int('unmapped', 'Unmapped', 'A state outside the configured mapping'),
      int('automated', 'Automated', 'UI + API'),
      int('automatable', 'Automatable', 'Automated + pending'),
      { key: 'coverage', label: 'Automation coverage', unit: '% · n = automatable', num: true, value: (row) => (isNA(q(row).coverage_pct) ? null : q(row).coverage_pct.v), cell: (row) => numNode(q(row).coverage_pct, 'pct', notes, { den: true }) },
      { key: 'classified', label: 'Classification coverage', unit: 'classified of active', num: true, value: (row) => (q(row).active ? q(row).classified / q(row).active : null), cell: (row) => (q(row).active ? share(q(row).classified, q(row).active) : naNode('no active test case', notes)) },
    ],
  }), notes.render()];
}

function analysesTable(view) {
  const notes = new Notes();
  const col = (key, label, unit, field, kind) => ({ key, label, unit, num: true, value: (row) => (isNA(row[field]) ? null : row[field].v), cell: (row) => numNode(row[field], kind, notes) });
  return [buildTable({
    id: 'analyses', label: 'Repository analyses', rows: view.analyses, rowKey: (row) => row.repo_id, empty: 'No repository analysis in this selection.',
    columns: [
      { key: 'name', label: 'Repository', head: true, value: (row) => row.name, cell: (row) => row.name },
      col('coverage', 'Code coverage', '%', 'coverage_pct', 'pct'),
      col('tests', 'Unit tests', 'tests', 'unit_tests', 'int'),
      col('pass', 'Pass rate', '%', 'pass_pct', 'pct'),
      { key: 'date', label: 'Analysis date', unit: 'UTC', value: (row) => row.analysed_at || null, cell: (row) => (row.analysed_at ? fmtDate(row.analysed_at) : naNode('no analysis for this repository at this date', notes)) },
    ],
  }), notes.render()];
}

function securityTables(view, meta) {
  const sec = view.security;
  const notes = new Notes();
  const measures = [
    { key: 'open_critical_high', label: 'Open critical and high vulnerabilities', num: sec.open_critical_high, kind: 'int', unit: 'findings', basis: 'distinct open SAST findings' },
    { key: 'mean_time_to_fix', label: 'Mean time to fix', num: sec.mean_time_to_fix_seconds, kind: 'duration', unit: 'time', basis: (n) => `n = ${fmtInt(n.n)} findings fixed in the period`, flow: true },
    { key: 'open_dependency', label: 'Open dependency alerts', num: sec.open_dependency, kind: 'int', unit: 'alerts', basis: 'distinct open alerts' },
    { key: 'secrets_exposed', label: 'Secrets exposed in code', num: sec.secrets_exposed, kind: 'int', unit: 'detections', basis: 'distinct open detections' },
  ];
  const table = buildTable({
    id: 'security', label: 'Security measures', sortable: false, rows: measures, rowKey: (row) => row.key,
    columns: [
      { key: 'measure', label: 'Measure', head: true, value: (row) => row.label, cell: (row) => [row.label, ' ', row.flow ? kindTag('cumulative') : kindTag('as of')] },
      { key: 'value', label: 'Value', num: true, value: (row) => row.num.v, cell: (row) => numNode(row.num, row.kind, notes) },
      { key: 'unit', label: 'Unit', value: (row) => row.unit, cell: (row) => row.unit },
      { key: 'basis', label: 'Basis', value: () => '', cell: (row) => (isNA(row.num) ? h('span', { class: 'muted' }, 'source missing or no sample') : typeof row.basis === 'function' ? row.basis(row.num) : row.basis) },
    ],
  });
  const cutoff = new Date(meta.cutoff).getTime();
  const feeds = buildTable({
    id: 'feeds', label: 'Security source feeds', rows: sec.feeds || [], rowKey: (row) => `${row.source}-${row.scope}`,
    empty: 'No approved security feed: every security measure is N/A (source missing).',
    columns: [
      { key: 'source', label: 'Source feed', head: true, value: (row) => row.source, cell: (row) => row.source },
      { key: 'scope', label: 'Scope', value: (row) => row.scope, cell: (row) => row.scope },
      { key: 'categories', label: 'Covers', value: (row) => (row.categories || []).join(', '), cell: (row) => (row.categories || []).join(', ') || '—' },
      { key: 'observed', label: 'Observed', value: (row) => row.observed_at, cell: (row) => fmtDateTime(row.observed_at) },
      { key: 'age', label: 'Source age', unit: 'at cutoff', num: true, value: (row) => (cutoff - new Date(row.observed_at).getTime()) / 1000, cell: (row) => fmtDuration(Math.max(0, (cutoff - new Date(row.observed_at).getTime()) / 1000)) },
      { key: 'complete', label: 'Complete', value: (row) => (row.complete ? 'yes' : 'no'), cell: (row) => (row.complete ? 'yes' : 'no') },
    ],
  });
  return [table, notes.render(), h('h3', { class: 'sub-head' }, 'Source feeds'), feeds];
}

function scansTable(view) {
  const notes = new Notes();
  const all = [...view.scans, view.scan_total];
  const severities = [...new Set(all.flatMap((r) => Object.keys(r.new_by_severity || {})))].sort((a, b) => {
    const ia = SEVERITY_ORDER.indexOf(a.toLowerCase());
    const ib = SEVERITY_ORDER.indexOf(b.toLowerCase());
    return (ia < 0 ? 99 : ia) - (ib < 0 ? 99 : ib) || a.localeCompare(b);
  });
  const NO_COMPARISON = 'no qualifying PR with a usable scan comparison';
  const newTotal = (row) => Object.values(row.new_by_severity || {}).reduce((a, b) => a + b, 0);
  return [buildTable({
    id: 'scans', label: 'New Veracode findings on qualifying PRs', rows: view.scans, foot: view.scans.length ? [view.scan_total] : [],
    rowKey: (row) => row.repo_id || 'total', empty: 'No qualifying PR in this selection.',
    columns: [
      { key: 'name', label: 'Repository', head: true, value: (row) => row.name, cell: (row) => row.name },
      {
        key: 'new', label: 'New findings', unit: 'all severities', num: true, value: (row) => (row.compared ? newTotal(row) : null),
        cell: (row) => (row.compared ? fmtInt(newTotal(row)) : naNode(NO_COMPARISON, notes)),
      },
      ...severities.map((sev) => ({
        key: `sev-${sev}`, label: `New ${sev}`, num: true, value: (row) => (row.compared ? (row.new_by_severity || {})[sev] || 0 : null),
        cell: (row) => (row.compared ? fmtInt((row.new_by_severity || {})[sev] || 0) : naNode(NO_COMPARISON, notes)),
      })),
      { key: 'compared', label: 'PRs with usable comparison', unit: 'of qualifying PRs', num: true, value: (row) => (row.qual_prs ? row.compared / row.qual_prs : null), cell: (row) => share(row.compared, row.qual_prs) },
      {
        key: 'reasons', label: 'Top N/A reasons',
        cell: (row) => {
          const reasons = Object.entries(row.na_reasons || {}).sort((a, b) => b[1] - a[1]).slice(0, 3);
          if (!reasons.length) return '—';
          return h('ul', { class: 'evidence' }, reasons.map(([reason, n]) => h('li', null, `${fmtInt(n)} · ${reason}`)));
        },
      },
    ],
  }), notes.render()];
}

export const initiativesView = {
  title: 'Initiatives and quality',

  async load(st) {
    const out = { view: null, bugs: null, bugsErr: null };
    const [viewRes, bugsRes] = await Promise.allSettled([
      api('/api/initiatives', filterParams(st)),
      st.bugs ? api('/api/bugs', { scope: st.bugs, limit: st.all ? 5000 : 200 }) : Promise.resolve(null),
    ]);
    if (viewRes.status === 'rejected') throw viewRes.reason;
    out.view = viewRes.value;
    if (bugsRes.status === 'fulfilled') out.bugs = bugsRes.value;
    else out.bugsErr = bugsRes.reason;
    return out;
  },

  render(st, data, meta) {
    const view = data.view;
    const projects = view.projects.map((p) => {
      const [mapping, mappingTitle] = MAPPING[p.config_state] || [lower(p.config_state), ''];
      return { scope: `project:${p.project_id}`, label: p.key, sub: p.name, mapping: `mapping ${mapping}`, mappingTitle, summary: p.summary };
    });
    const teams = view.teams.map((t) => ({
      scope: `team:${t.key}`, label: t.key, sub: t.name, mapping: 'mapped team',
      mappingTitle: `Explicit scope mapping${t.modules && t.modules.length ? `: modules ${t.modules.join(', ')}` : ''}`, summary: t.bugs,
    }));
    const site = { scope: 'site', label: 'All bugs', sub: 'site total', mapping: '', summary: view.site };
    const scopes = [site, ...projects, ...teams];

    const notes = new Notes();
    const bugTable = buildTable({
      id: 'init', label: 'Bugs by initiative and mapped team',
      groups: [{ label: 'Initiatives (ticket prefix)', rows: projects }, { label: 'Mapped teams', rows: teams }],
      foot: [site], rowKey: (row) => row.scope,
      rowClass: (row) => (row.scope === st.bugs ? 'is-open' : ''),
      columns: bugColumns(notes, (scope) => navigate({ bugs: scope, all: false }, { replace: true }), st.bugs),
    });

    const out = h('div', { class: 'view' },
      viewHead('Initiatives and quality',
        chip('Site-wide', 'Bugs are grouped by initiative and mapped team; the organisation scope does not filter them'),
        ' ', h('span', { class: 'muted' }, `${periodText(view.period)} · never attributed to individuals`)));

    out.append(card('Bugs by initiative', {
      id: 'initiatives', tags: [kindTag('as of', 'cutoff'), h('span', { class: 'muted' }, 'flows in period')],
      controls: csvLink('initiatives', filterParams(st), 'initiative bug measures'),
    }, bugTable, notes.render(),
    view.note ? h('details', { class: 'note', data: { dk: 'bug-definitions' } }, h('summary', null, 'Definitions'), h('p', null, view.note)) : null));

    if (st.bugs) {
      const open = scopes.find((s) => s.scope === st.bugs);
      if (data.bugs || data.bugsErr) out.append(bugList(st, data, open ? `${open.label}${open.sub ? ` · ${open.sub}` : ''}` : st.bugs));
    }

    // Bug trend: raised and resolved share one unit and one axis.
    const trendScope = scopes.find((s) => s.scope === st.trend) || site;
    const monthly = trendScope.summary.monthly || [];
    const select = h('select', { id: 'bug-trend-scope', data: { fk: 'bug-trend-scope' }, on: { change: (e) => navigate({ trend: e.target.value === 'site' ? '' : e.target.value }, { replace: true }) } },
      h('option', { value: 'site' }, 'All bugs (site)'),
      h('optgroup', { label: 'Initiatives' }, projects.map((p) => h('option', { value: p.scope }, `${p.label} · ${p.sub}`))),
      teams.length ? h('optgroup', { label: 'Mapped teams' }, teams.map((t) => h('option', { value: t.scope }, `${t.label} · ${t.sub}`))) : null);
    select.value = trendScope.scope;
    const figure = h('figure', { class: 'chart-fig' },
      h('figcaption', null, h('strong', null, 'Bugs raised and resolved'), ' ', h('span', { class: 'muted' }, 'eligible bugs per month')));
    const partial = view.period.partial_month || '';
    columnChart(figure, {
      months: monthly.map((m) => ({ month: m.month, partial: m.month === partial })),
      kind: 'int', unit: 'bugs', selected: '', onSelect: null, label: `Bugs raised and resolved per month, ${trendScope.label}`,
      series: [
        { label: 'Raised', values: monthly.map((m) => count(m.raised)) },
        { label: 'Resolved', values: monthly.map((m) => count(m.resolved)) },
      ],
    });
    const trendTable = buildTable({
      id: 'bugtrend', label: 'Bugs raised and resolved per month', sortable: false, rows: monthly, rowKey: (row) => row.month,
      columns: [
        { key: 'month', label: 'Month', head: true, value: (row) => row.month, cell: (row) => [fmtMonth(row.month), row.month === partial ? [' ', chip('month-to-date', 'Partial month: data through the reporting cutoff', 'mtd')] : null] },
        { key: 'raised', label: 'Raised', unit: 'bugs', num: true, value: (row) => row.raised, cell: (row) => fmtInt(row.raised) },
        { key: 'resolved', label: 'Resolved', unit: 'bugs', num: true, value: (row) => row.resolved, cell: (row) => fmtInt(row.resolved) },
      ],
    });
    out.append(card('Bug trend', {
      id: 'bug-trend', tags: kindTag('monthly flow'),
      controls: [h('label', { class: 'field', for: 'bug-trend-scope' }, 'Scope'), select],
    }, figure, h('details', { class: 'chart-table', data: { dk: 'bug-trend-table' } }, h('summary', null, 'Table'), trendTable)));

    out.append(card('Mapped teams and QA suites', { id: 'qa', tags: kindTag('as of', 'cutoff') }, qaTable(view)));
    out.append(card('Repository analyses', { id: 'analyses', tags: kindTag('as of', fmtMonth(view.period.to)) }, analysesTable(view)));
    out.append(card('Security', { id: 'security', tags: kindTag('as of', fmtDateTime(view.security.as_of)) }, securityTables(view, meta)));
    out.append(card('New Veracode findings on PRs', { id: 'scans', tags: kindTag('cumulative') }, scansTable(view)));
    return out;
  },
};

// ---------------------------------------------------------------- sources

function coverageColumns(notes, full) {
  return [
    { key: 'source', label: 'Source', value: (row) => row.source, cell: (row) => row.source },
    { key: 'stream', label: 'Stream', value: (row) => row.stream, cell: (row) => row.stream },
    { key: 'label', label: 'Scope', head: true, value: (row) => row.label || row.scope, cell: (row) => row.label || row.scope },
    { key: 'status', label: 'Status', value: (row) => row.status, cell: (row) => chip(lower(row.status), '', 'state') },
    { key: 'detail', label: 'Detail', value: (row) => row.detail || '', cell: (row) => row.detail || '—', cls: 'wrap' },
    { key: 'through', label: 'Data through', unit: 'UTC', value: (row) => row.data_through || null, cell: (row) => (row.data_through ? fmtDateTime(row.data_through).replace(' UTC', '') : naNode('no data-through instant recorded', notes)) },
    { key: 'success', label: 'Last successful refresh', unit: 'UTC', value: (row) => row.last_success || null, cell: (row) => (row.last_success ? fmtDateTime(row.last_success).replace(' UTC', '') : naNode('never refreshed successfully', notes)) },
    full ? { key: 'sample', label: 'Sample size', num: true, value: (row) => (row.sample === undefined ? null : row.sample), cell: (row) => (row.sample === undefined || row.sample === null ? naNode('sample size not reported for this scope', notes) : fmtInt(row.sample)) } : null,
    { key: 'gaps', label: 'Gaps', num: true, value: (row) => row.gaps, cell: (row) => fmtInt(row.gaps) },
  ];
}

export const sourcesView = {
  title: 'Sources',

  async load() {
    const [coverage, branches] = await Promise.all([api('/api/coverage', { all: 1 }), api('/api/branches')]);
    return { coverage, branches };
  },

  render(st, data, meta) {
    const { coverage, branches } = data;
    const all = coverage.all || [];
    const notes = new Notes();
    const hasSample = (g) => all.some((r) => r.source === g.source && r.stream === g.stream && r.sample !== undefined && r.sample !== null);
    const time = (value, missing) => (value ? fmtDateTime(value).replace(' UTC', '') : naNode(missing, notes));
    const groups = buildTable({
      id: 'cov', label: 'Source coverage by stream', rows: coverage.groups, rowKey: (row) => `${row.source}-${row.stream}`,
      empty: 'No source coverage recorded for this run.',
      columns: [
        { key: 'stream', label: 'Scope or stream', head: true, value: (row) => `${row.source} ${row.stream}`, cell: (row) => `${row.source} · ${row.stream}` },
        { key: 'scopes', label: 'Scopes', num: true, value: (row) => row.scopes, cell: (row) => fmtInt(row.scopes) },
        { key: 'ok', label: 'OK', num: true, value: (row) => row.ok, cell: (row) => fmtInt(row.ok) },
        { key: 'partial', label: 'Partial', num: true, value: (row) => row.partial, cell: (row) => fmtInt(row.partial) },
        { key: 'failed', label: 'Failed', num: true, value: (row) => row.failed, cell: (row) => fmtInt(row.failed) },
        { key: 'unavailable', label: 'Unavailable', num: true, value: (row) => row.unavailable, cell: (row) => fmtInt(row.unavailable) },
        { key: 'success', label: 'Last successful refresh', unit: 'oldest, UTC', value: (row) => row.last_success || null, cell: (row) => time(row.last_success, 'no scope of this stream has refreshed successfully') },
        { key: 'through', label: 'Data through', unit: 'earliest, UTC', value: (row) => row.data_through || null, cell: (row) => time(row.data_through, 'no data-through instant recorded') },
        { key: 'sample', label: 'Sample size', num: true, value: (row) => (hasSample(row) ? row.sample : null), cell: (row) => (hasSample(row) ? fmtInt(row.sample) : naNode('sample size not reported by this stream', notes)) },
        { key: 'gaps', label: 'Gaps', num: true, value: (row) => row.gaps, cell: (row) => fmtInt(row.gaps) },
      ],
    });

    const attentionNotes = new Notes();
    const attention = buildTable({
      id: 'attention', label: 'Scopes needing attention', rows: coverage.attention, rowKey: (row) => `${row.source}-${row.stream}-${row.scope}`,
      empty: 'No scope needs attention.', columns: coverageColumns(attentionNotes, false),
    });

    const allNotes = new Notes();
    const allTable = buildTable({
      id: 'allcov', label: 'All source scopes', rows: all, rowKey: (row) => `${row.source}-${row.stream}-${row.scope}`,
      empty: 'No scope recorded.', columns: coverageColumns(allNotes, true),
    });

    const short = (ref) => String(ref || '').replace(/^refs\/heads\//, '');
    const branchNotes = new Notes();
    const branchTable = buildTable({
      id: 'branches', label: 'Branch rules by repository', rows: branches, rowKey: (row) => row.repo_id,
      empty: 'No repository discovered.',
      columns: [
        { key: 'name', label: 'Repository', head: true, value: (row) => row.name, cell: (row) => row.name },
        { key: 'status', label: 'Status', value: (row) => row.status, cell: (row) => chip(lower(row.status), '', 'state') },
        { key: 'default', label: 'Default ref', value: (row) => row.default_ref || '', cell: (row) => (row.default_ref ? short(row.default_ref) : naNode('no default ref (empty or inaccessible repository)', branchNotes)) },
        {
          key: 'contribution', label: 'Contribution branch history', value: (row) => (row.contribution || []).map((c) => c.ref).join(' '),
          cell: (row) => {
            const list = row.contribution || [];
            if (!list.length) return naNode('no contribution branch set or inferred', branchNotes);
            return h('ul', { class: 'evidence' }, list.map((c) => h('li', null,
              h('span', { class: 'evidence-name' }, short(c.ref)), ` · ${lower(c.origin)}`,
              c.from || c.to ? ` · ${c.from ? fmtDate(c.from) : 'start'} → ${c.to ? fmtDate(c.to) : 'now'}` : '')));
          },
        },
        {
          key: 'inference', label: 'Inference', value: (row) => (row.inference ? row.inference.status : ''),
          cell: (row) => (row.inference
            ? [chip(lower(row.inference.status), row.inference.note || '', 'state'), row.inference.ref ? ` ${short(row.inference.ref)}` : '', row.inference.applied ? '' : h('span', { class: 'den' }, ' not applied')]
            : naNode('no inference recorded for this repository', branchNotes)),
        },
        { key: 'sample', label: 'Sample', unit: 'completed PRs', num: true, value: (row) => (row.inference ? row.inference.sample : null), cell: (row) => (row.inference ? fmtInt(row.inference.sample) : '—') },
        {
          key: 'distribution', label: 'Target distribution',
          cell: (row) => {
            const dist = (row.inference && row.inference.distribution) || [];
            if (!dist.length) return '—';
            return h('ul', { class: 'evidence' }, dist.map((d) => h('li', null, `${short(d.ref)}: ${fmtInt(d.count)}`)));
          },
        },
      ],
    });

    const policy = meta.policy || {};
    const fact = (label, value) => h('div', null, h('dt', null, label), h('dd', null, value));
    const facts = h('dl', { class: 'facts' },
      fact('Metric run', `${meta.run_id} · ${meta.version}`),
      fact('Published', fmtDateTime(meta.published_at)),
      fact('Organisation snapshot', meta.snapshot_at ? `${fmtDateTime(meta.snapshot_at)}${meta.snapshot_complete ? '' : ' (incomplete)'}` : 'none'),
      fact('Commit LOC rules', policy.commit_loc_version || '—'),
      fact('Bot rules', policy.bots_version || '—'),
      fact('Oversize commit threshold', `${fmtInt(policy.oversize_threshold || 0)} changed lines`),
      fact('Approval vote', `≥ ${policy.approval_min_vote}`),
      fact('Root in totals', policy.include_root ? 'included' : 'excluded'),
      fact('QA-detection labels', (policy.qa_labels || []).join(', ') || 'none'),
      fact('Role', `${meta.role} · minimum group size ${meta.min_group_size}`));

    return h('div', { class: 'view' },
      viewHead('Sources', chip('Whole run', 'Source coverage describes the published run; scope, period and repository filters do not apply'),
        ' ', h('span', { class: 'muted' }, `data through ${fmtDateTime(meta.cutoff)}`)),
      card('Source coverage', { id: 'coverage', controls: csvLink('coverage', {}, 'source coverage') }, groups, notes.render()),
      card('Scopes needing attention', { id: 'attention', tags: h('span', { class: 'muted' }, `${fmtInt(coverage.attention.length)} of ${fmtInt(all.length)} scopes`) },
        attention, attentionNotes.render(),
        h('details', { class: 'chart-table', data: { dk: 'all-scopes' } }, h('summary', null, `All ${fmtInt(all.length)} scopes`), allTable, allNotes.render())),
      card('Branch rules', { id: 'branches' }, branchTable, branchNotes.render()),
      card('Run and policy', { id: 'policy' }, facts,
        (meta.notes || []).length ? h('ul', { class: 'notes plain' }, meta.notes.map((n) => h('li', null, n))) : null));
  },
};

// ---------------------------------------------------------------- outside contributors

export const outsideView = {
  title: 'Outside contributors',

  async load(st) {
    return { rows: await api('/api/outside', filterParams(st)) };
  },

  render(st, data) {
    const int = (key, label, unit, get) => ({ key, label, unit, num: true, value: get, cell: (row) => fmtInt(get(row)) });
    const table = buildTable({
      id: 'outside', label: 'Outside, unmatched and ambiguous contributors', rows: data.rows, rowKey: (row) => row.actor_key,
      empty: 'No outside, unmatched or ambiguous contributor has activity in this selection.',
      columns: [
        { key: 'label', label: 'Contributor', head: true, value: (row) => row.label, cell: (row) => row.label },
        { key: 'class', label: 'Class', value: (row) => row.class, cell: (row) => classChip(row.class) },
        { key: 'method', label: 'Mapping provenance', value: (row) => row.method || '', cell: (row) => row.method || '—' },
        int('commits', 'Commits', '', (row) => row.commits),
        int('added', 'LOC added', 'lines', (row) => row.added),
        int('removed', 'LOC removed', 'lines', (row) => row.removed),
        int('net', 'Net LOC', 'lines', (row) => row.added - row.removed),
        int('authored', 'PRs authored', '', (row) => row.prs_authored),
        int('completed', 'PRs completed', '', (row) => row.prs_completed),
        int('merged', 'PRs merged', '', (row) => row.prs_merged),
        int('reviewed', 'PRs reviewed', 'participations', (row) => row.participations),
        int('approvals', 'Approvals', '', (row) => row.approvals),
        int('comments', 'Comments', '', (row) => row.comments),
      ],
    });
    return h('div', { class: 'view' },
      viewHead('Outside contributors', chip('Not in totals', 'Verified-outside, unmatched and ambiguous identities are kept out of every organisation total'),
        ' ', kindTag('cumulative')),
      card('Outside, unmatched and ambiguous', {
        id: 'outside', tags: h('span', { class: 'muted' }, `${fmtInt(data.rows.length)} contributors`),
        controls: csvLink('outside', filterParams(st), 'outside contributors'),
      }, table));
  },
};
