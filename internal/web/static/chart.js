// Monthly column chart drawn as inline SVG with DOM APIs.
//
// One y-axis with a zero baseline (signed measures stay visibly negative), thin columns with a rounded
// data end, hairline grid, a hatched month-to-date column that is also labelled "MTD", and a row of real
// buttons over the plot so a month can be selected by pointer or keyboard. The same numbers are always
// available in the table next to the chart; colours carry no better/worse meaning.

import { h, svg, nextId, fmtValue, fmtInt, fmtMonth, monthAbbr, isNA, isRestrictedNum, attachTip, hideTip } from './lib.js';

const charts = new Set();

/** Stops the resize observers of every chart of the previous render. */
export function disposeCharts() {
  for (const chart of charts) chart.destroy();
  charts.clear();
}

function niceStep(span, target) {
  const raw = span / target;
  const pow = 10 ** Math.floor(Math.log10(raw));
  const f = raw / pow;
  const mult = f <= 1 ? 1 : f <= 2 ? 2 : f <= 2.5 ? 2.5 : f <= 5 ? 5 : 10;
  return mult * pow;
}

function round(value) {
  return Math.round(value * 1e6) / 1e6;
}

/** Tick values and their labels for the value domain [lo, hi] (which always includes zero). */
function scaleFor(lo, hi, kind) {
  let unit = 1;
  let suffix = '';
  if (kind === 'duration') {
    const max = Math.max(Math.abs(lo), Math.abs(hi));
    if (max >= 2 * 86400) [unit, suffix] = [86400, 'd'];
    else if (max >= 2 * 3600) [unit, suffix] = [3600, 'h'];
    else if (max >= 120) [unit, suffix] = [60, 'm'];
    else suffix = 's';
  }
  let a = lo / unit;
  let b = hi / unit;
  if (a === b) b = a + 1;
  let step = niceStep(b - a, 4);
  if ((kind === 'int' || kind === 'duration') && step < 1) step = 1;
  if ((kind === 'int' || kind === 'duration') && !Number.isInteger(step)) step = Math.ceil(step);
  a = Math.floor(round(a / step)) * step;
  b = Math.ceil(round(b / step)) * step;
  if (kind === 'pct' && b > 100 && hi <= 100) b = 100;
  const ticks = [];
  for (let v = a; v <= b + step / 1e3; v += step) ticks.push(round(v));
  if (ticks[ticks.length - 1] < b) ticks.push(b);
  const big = Math.max(Math.abs(a), Math.abs(b)) >= 10000;
  const digits = Number.isInteger(step) ? 0 : step * 10 === Math.round(step * 10) ? 1 : 2;
  const label = (v) => {
    if (kind === 'duration') return `${fmtInt(v)}${suffix}`;
    if (kind === 'pct') return `${fmtInt(v)}%`;
    if (big) {
      const abs = Math.abs(v);
      const sign = v < 0 ? '−' : '';
      if (abs >= 1e6) return `${sign}${round(abs / 1e6)}M`;
      if (abs >= 1e3) return `${sign}${round(abs / 1e3)}K`;
      return `${sign}${abs}`;
    }
    const text = Math.abs(v).toLocaleString('en-GB', { minimumFractionDigits: digits, maximumFractionDigits: digits });
    return v < 0 ? `−${text}` : text;
  };
  return { ticks: ticks.map((v) => v * unit), lo: a * unit, hi: b * unit, labels: ticks.map(label) };
}

/** A column with a 4px rounded data end and a square end on the baseline. */
function columnPath(x, w, yBase, yTip) {
  const up = yTip < yBase;
  const height = Math.abs(yBase - yTip);
  const r = Math.min(4, w / 2, height);
  const d = up ? 1 : -1; // direction from tip towards the baseline
  return `M${x},${yBase} L${x},${yTip + d * r} Q${x},${yTip} ${x + r},${yTip} L${x + w - r},${yTip} Q${x + w},${yTip} ${x + w},${yTip + d * r} L${x + w},${yBase} Z`;
}

/**
 * cfg.months    [{month: 'YYYY-MM', partial}]
 * cfg.series    [{label, values: [Num], den}] — one or two series sharing the unit and the axis
 * cfg.kind      int | rate | pct | duration
 * cfg.unit      y-axis unit, printed above the axis
 * cfg.selected  'YYYY-MM' or ''
 * cfg.onSelect  (month) => void — makes months selectable (press again to clear)
 * cfg.label     accessible name of the chart
 * cfg.axis      'calendar': month labels at calendar-aligned steps (every 1, 2, 3 or 6 months, then every 1, 2, 3,
 *               5 or 10 years) chosen from the column width, so long ranges never overlap; default: every k-th
 *               month counted from the latest one
 */
export function columnChart(host, cfg) {
  const id = nextId('chart');
  const many = cfg.series.length > 1;
  const months = cfg.months;
  const n = months.length;
  const hasPartial = months.some((m) => m.partial);
  const calendar = cfg.axis === 'calendar';

  const plot = h('div', { class: 'chart-plot' });
  const hits = h('div', {
    class: 'chart-hits',
    role: cfg.onSelect ? 'toolbar' : null,
    'aria-orientation': cfg.onSelect ? 'horizontal' : null,
    'aria-label': cfg.onSelect ? 'Months: arrow keys move, Enter selects or clears a month' : null,
    'aria-hidden': cfg.onSelect ? null : 'true',
  });
  const legend = h('div', { class: 'legend' });
  if (many) {
    cfg.series.forEach((s, si) => legend.append(h('span', { class: 'legend-item' }, h('span', { class: `swatch s${si + 1}`, 'aria-hidden': 'true' }), s.label)));
  }
  if (hasPartial) {
    legend.append(h('span', { class: 'legend-item' }, h('span', { class: 'swatch mtd', 'aria-hidden': 'true' }), 'MTD = month-to-date'));
  }
  legend.append(h('span', { class: 'legend-item' }, 'Calendar months, UTC'));
  host.append(h('div', { class: 'chart', role: 'group', 'aria-label': cfg.label }, plot, hits), legend);

  const valueText = (num) => {
    if (isRestrictedNum(num)) return 'restricted (needs the people role)';
    if (isNA(num)) return `N/A (${(num && num.na) || 'not available'})`;
    return `${fmtValue(num.v, cfg.kind)} ${cfg.unit}`;
  };

  const tipFor = (i) => () => {
    const m = months[i];
    const rows = cfg.series.map((s, si) => {
      const num = s.values[i];
      return h('div', { class: 'tip-row' },
        many ? h('span', { class: `tip-key s${si + 1}`, 'aria-hidden': 'true' }) : null,
        h('strong', null, isRestrictedNum(num) ? 'restricted' : isNA(num) ? 'N/A' : fmtValue(num.v, cfg.kind)),
        ' ', many ? s.label : isNA(num) ? '' : cfg.unit,
        isRestrictedNum(num) ? h('span', { class: 'tip-sub' }, ' — needs the people role')
          : isNA(num) ? h('span', { class: 'tip-sub' }, ` — ${(num && num.na) || 'not available'}`)
            : s.den && num.n ? h('span', { class: 'tip-sub' }, ` · n = ${fmtInt(num.n)} ${s.den}`) : null);
    });
    return [h('div', { class: 'tip-title' }, fmtMonth(m.month), m.partial ? ' · month-to-date' : ''), ...rows];
  };

  // One hit target per month: a real button when months are selectable, otherwise a hover target.
  const targets = months.map((m, i) => {
    const pressed = cfg.selected === m.month;
    let el;
    if (cfg.onSelect) {
      const text = cfg.series.map((s) => (many ? `${s.label} ${valueText(s.values[i])}` : valueText(s.values[i]))).join(', ');
      el = h('button', {
        type: 'button',
        class: 'chart-hit',
        'aria-pressed': pressed ? 'true' : 'false',
        'aria-label': `${fmtMonth(m.month)}${m.partial ? ' (month-to-date)' : ''}: ${text}. ${pressed ? 'Selected, press to clear' : 'Press for month detail'}`,
        tabindex: '-1',
        data: { fk: `month-${m.month}`, month: m.month },
        on: { click: () => cfg.onSelect(m.month) },
      });
    } else {
      el = h('span', { class: 'chart-hit' });
    }
    attachTip(el, tipFor(i));
    hits.append(el);
    return el;
  });

  if (cfg.onSelect && n) {
    // Roving tabindex: the chart is one tab stop; arrows walk the months.
    let active = months.findIndex((m) => m.month === cfg.selected);
    if (active < 0) active = n - 1;
    targets[active].tabIndex = 0;
    hits.addEventListener('focusin', (e) => {
      const i = targets.indexOf(e.target);
      if (i < 0) return;
      for (const t of targets) t.tabIndex = -1;
      targets[i].tabIndex = 0;
    });
    hits.addEventListener('keydown', (e) => {
      const i = targets.indexOf(document.activeElement);
      if (i < 0) return;
      let j = i;
      if (e.key === 'ArrowRight') j = Math.min(n - 1, i + 1);
      else if (e.key === 'ArrowLeft') j = Math.max(0, i - 1);
      else if (e.key === 'Home') j = 0;
      else if (e.key === 'End') j = n - 1;
      else return;
      e.preventDefault();
      targets[j].focus();
    });
  }

  function draw() {
    const width = Math.floor(plot.clientWidth);
    if (width < 40 || !n) return;
    const height = width < 520 ? 220 : 260;

    const values = [];
    for (const s of cfg.series) for (const num of s.values) if (!isNA(num)) values.push(num.v);
    const lo = Math.min(0, ...values);
    let hi = Math.max(0, ...values);
    if (lo === 0 && hi === 0) hi = kindDefaultMax(cfg.kind);
    const scale = scaleFor(lo, hi, cfg.kind);

    const longest = Math.max(...scale.labels.map((t) => t.length));
    const mL = Math.max(30, Math.round(longest * 6.6) + 12);
    const mR = 10;
    const mT = 30;
    const mB = 40;
    const plotW = width - mL - mR;
    const plotH = height - mT - mB;
    const band = plotW / n;
    const y = (v) => mT + (plotH * (scale.hi - v)) / (scale.hi - scale.lo);
    const y0 = y(0);

    const root = svg('svg', { class: 'chart-svg', width, height, viewBox: `0 0 ${width} ${height}`, 'aria-hidden': 'true', focusable: 'false' });

    // Month-to-date hatch: 45° lines in the series colour over a tint of it (pattern, never colour alone).
    const defs = svg('defs');
    cfg.series.forEach((s, si) => {
      defs.append(svg('pattern', { id: `${id}-hatch-${si + 1}`, width: 6, height: 6, patternUnits: 'userSpaceOnUse', patternTransform: 'rotate(45)' },
        svg('rect', { width: 6, height: 6, class: `hatch-bg s${si + 1}` }),
        svg('line', { x1: 1.5, y1: 0, x2: 1.5, y2: 6, class: `hatch-line s${si + 1}` })));
    });
    root.append(defs);

    root.append(svg('text', { x: 0, y: 12, class: 'axis-title' }, cfg.unit));

    scale.ticks.forEach((t, i) => {
      const ty = Math.round(y(t)) + 0.5;
      root.append(svg('line', { x1: mL, x2: width - mR, y1: ty, y2: ty, class: t === 0 ? 'baseline' : 'grid' }));
      root.append(svg('text', { x: mL - 6, y: ty, dy: '0.32em', class: 'tick', 'text-anchor': 'end' }, scale.labels[i]));
    });

    // Columns.
    const single = !many;
    const barW = Math.max(2, Math.min(many ? 12 : 24, many ? (band - 6) / 2 : band * 0.62));
    const selectedIndex = months.findIndex((m) => m.month === cfg.selected);
    const labelSlots = [];
    cfg.series.forEach((s, si) => {
      s.values.forEach((num, i) => {
        const cx = mL + band * (i + 0.5);
        if (isRestrictedNum(num)) {
          // Withheld month: an empty slot with the word, never a zero-height column.
          if (s.values === cfg.series.find((x) => isRestrictedNum(x.values[i])).values) {
            const above = y0 - mT >= 62;
            const attrs = { class: 'restricted-mark', 'data-month': months[i].month };
            if (band >= 60) root.append(svg('text', { ...attrs, x: cx, y: above ? y0 - 6 : y0 + 14, 'text-anchor': 'middle' }, 'restricted'));
            else {
              const tx = round(cx + 3.5);
              const ty = above ? y0 - 6 : y0 + 6;
              root.append(svg('text', { ...attrs, x: tx, y: ty, transform: `rotate(-90 ${tx} ${ty})`, 'text-anchor': above ? 'start' : 'end' }, 'restricted'));
            }
          }
          return;
        }
        if (isNA(num)) {
          // On a calendar axis with very thin columns (years of months) the N/A marks would only add noise.
          if (single && !(calendar && band < 8)) root.append(svg('text', { x: cx, y: y0 - 5, class: 'na-mark', 'text-anchor': 'middle' }, band >= 26 ? 'N/A' : '–'));
          return;
        }
        if (num.v === 0) return;
        const x = many ? cx - barW - 1 + si * (barW + 2) : cx - barW / 2;
        const partial = months[i].partial;
        const cls = ['bar', partial ? 'mtd' : `s${si + 1}`, i === selectedIndex ? 'is-selected' : ''].filter(Boolean).join(' ');
        const attrs = { d: columnPath(round(x), round(barW), y0, round(y(num.v))), class: cls, 'data-month': months[i].month };
        if (partial) attrs.fill = `url(#${id}-hatch-${si + 1})`;
        root.append(svg('path', attrs));
      });
    });

    // Direct labels: only the selected month, the extremes and the latest month — never every column.
    if (single) {
      const vals = cfg.series[0].values;
      const known = vals.map((num, i) => (isNA(num) ? null : i)).filter((i) => i !== null);
      if (known.length) {
        const maxI = known.reduce((a, b) => (vals[b].v > vals[a].v ? b : a));
        const minI = known.reduce((a, b) => (vals[b].v < vals[a].v ? b : a));
        const wanted = [selectedIndex, maxI, vals[minI].v < 0 ? minI : -1, known[known.length - 1]];
        for (const i of wanted) {
          if (i < 0 || isNA(vals[i]) || labelSlots.some((j) => Math.abs(j - i) * band < 46)) continue;
          labelSlots.push(i);
          const v = vals[i].v;
          const ty = v >= 0 ? y(v) - 5 : y(v) + 13;
          root.append(svg('text', { x: mL + band * (i + 0.5), y: round(ty), class: 'val-label', 'text-anchor': 'middle' }, fmtValue(v, cfg.kind)));
        }
      }
    }

    if (calendar) {
      calendarAxis(root, months, mL, band, height - mB);
      finishDraw();
      return;
    }

    // Month axis: every k-th label counted from the latest month, the year under the first label of each year.
    const every = Math.max(1, Math.ceil(34 / band));
    let lastYear = '';
    months.forEach((m, i) => {
      const cx = mL + band * (i + 0.5);
      // The selected month is always labelled; its neighbours give way when labels would collide.
      const crowded = selectedIndex >= 0 && i !== selectedIndex && Math.abs(i - selectedIndex) * band < 34;
      const shown = (n - 1 - i) % every === 0 && !crowded;
      if (i === selectedIndex) root.append(svg('rect', { x: round(cx - Math.min(band, 30) / 2), y: height - mB + 3, width: round(Math.min(band, 30)), height: 3, rx: 1.5, class: 'sel-mark' }));
      if (!shown && i !== selectedIndex) return;
      root.append(svg('text', { x: cx, y: height - mB + 19, class: `tick month${i === selectedIndex ? ' is-selected' : ''}`, 'text-anchor': 'middle' }, monthAbbr(m.month)));
      const year = m.month.slice(0, 4);
      if (m.partial) {
        root.append(svg('text', { x: cx, y: height - mB + 33, class: 'tick mtd-label', 'text-anchor': 'middle' }, 'MTD'));
      } else if (shown && year !== lastYear) {
        root.append(svg('text', { x: cx, y: height - mB + 33, class: 'tick year', 'text-anchor': 'middle' }, year));
      }
      if (shown) lastYear = year;
    });

    finishDraw();

    function finishDraw() {
      plot.replaceChildren(root);
      plot.style.height = `${height}px`;
      targets.forEach((el, i) => {
        el.style.left = `${round(mL + band * i)}px`;
        el.style.width = `${round(band)}px`;
        el.style.top = `${mT - 8}px`;
        el.style.height = `${plotH + 8 + mB}px`;
      });
    }
  }

  let frame = 0;
  const observer = new ResizeObserver(() => {
    cancelAnimationFrame(frame);
    frame = requestAnimationFrame(draw);
  });
  observer.observe(plot);
  draw();

  const chart = {
    destroy() {
      observer.disconnect();
      cancelAnimationFrame(frame);
      hideTip();
    },
  };
  charts.add(chart);
  return chart;
}

// Calendar-aligned label steps in months: the smallest one whose labels fit is used.
const CALENDAR_STEPS = [1, 2, 3, 6, 12, 24, 36, 60, 120];

/** Month labels for a calendar axis; every column stays drawn, only the labels thin out. */
function calendarAxis(root, months, mL, band, axisY) {
  const step = CALENDAR_STEPS.find((s) => s * band >= (s < 12 ? 34 : 40)) || 120;
  let yearShown = '';
  months.forEach((m, i) => {
    const year = Number(m.month.slice(0, 4));
    const mon = Number(m.month.slice(5, 7)) - 1;
    if (step < 12) {
      if (mon % step !== 0) return;
      const cx = mL + band * (i + 0.5);
      root.append(svg('text', { x: cx, y: axisY + 19, class: 'tick month', 'text-anchor': 'middle' }, monthAbbr(m.month)));
      // The year under January and under the first label of the range.
      if (mon === 0 || !yearShown) {
        root.append(svg('text', { x: cx, y: axisY + 33, class: 'tick year', 'text-anchor': 'middle' }, String(year)));
        yearShown = String(year);
      }
      return;
    }
    // Whole years: the label starts at the January boundary, with a short tick on the axis.
    if (mon !== 0 || year % (step / 12) !== 0) return;
    const x = round(mL + band * i) + 0.5;
    root.append(svg('line', { x1: x, x2: x, y1: axisY, y2: axisY + 5, class: 'baseline' }));
    root.append(svg('text', { x: x + 3, y: axisY + 19, class: 'tick year', 'text-anchor': 'start' }, String(year)));
  });
}

function kindDefaultMax(kind) {
  if (kind === 'pct') return 100;
  if (kind === 'duration') return 3600;
  return 1;
}
