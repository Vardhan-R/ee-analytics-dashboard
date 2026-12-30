#!/usr/bin/env node
// Browser check of the dashboard, without dependencies (Node 24: global fetch and WebSocket).
//
// Launches the installed Chrome headless, drives it over the DevTools protocol against a running
// dashboard and exits non-zero when an assertion fails. Interaction uses real key events
// (Input.dispatchKeyEvent), so it also proves that the views are operable by keyboard.
//
//   node scripts/ui-test.mjs
//   EE_UI_BASE=http://127.0.0.1:8791 CHROME_BIN=/path/to/chrome node scripts/ui-test.mjs
//   EE_UI_WIDTHS=390 EE_UI_VERBOSE=1 node scripts/ui-test.mjs     (one width, step names on stderr)
//
// Screenshots of every view at both widths are written to var/ui-screens/ for human review.

import { spawn } from 'node:child_process';
import { access, mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const BASE = (process.env.EE_UI_BASE || 'http://127.0.0.1:8791').replace(/\/+$/, '');
const CHROME = process.env.CHROME_BIN || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';
const SHOTS = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', 'var', 'ui-screens');
const VIEWPORTS = [
  { name: 'wide', width: 1280, height: 900, mobile: false },
  { name: 'narrow', width: 390, height: 844, mobile: true },
];
const NO_ACTIVITY = 'No recorded activity for this selection';

// ---------------------------------------------------------------- results

const results = [];

function check(name, ok, detail = '') {
  results.push({ name, ok: Boolean(ok), detail: ok ? '' : String(detail) });
  return Boolean(ok);
}

// A browser that stops answering ends the run: every later step would only wait for its own timeout.
class BrowserGone extends Error {}

async function step(name, fn) {
  if (process.env.EE_UI_VERBOSE) console.error(`... ${name}`);
  try {
    await fn();
  } catch (err) {
    check(name, false, err && err.message ? err.message : err);
    if (err instanceof BrowserGone) throw err;
  }
}

// ---------------------------------------------------------------- DevTools protocol

class Session {
  constructor(ws) {
    this.ws = ws;
    this.nextId = 0;
    this.pending = new Map();
    this.listeners = [];
    this.sessionId = undefined;
    ws.addEventListener('message', (ev) => {
      const msg = JSON.parse(ev.data);
      if (msg.id !== undefined) {
        const p = this.pending.get(msg.id);
        if (!p) return;
        this.pending.delete(msg.id);
        if (msg.error) p.reject(new Error(`${p.method}: ${msg.error.message}`));
        else p.resolve(msg.result);
      } else {
        for (const fn of this.listeners) fn(msg);
      }
    });
  }

  send(method, params = {}) {
    const id = ++this.nextId;
    const payload = { id, method, params };
    if (this.sessionId) payload.sessionId = this.sessionId;
    return new Promise((resolve, reject) => {
      // A protocol call that never answers must fail the step, not hang the run.
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new BrowserGone(`${method}: no answer from the browser within 20 s`));
      }, 20000);
      this.pending.set(id, {
        method,
        resolve: (value) => { clearTimeout(timer); resolve(value); },
        reject: (err) => { clearTimeout(timer); reject(err); },
      });
      this.ws.send(JSON.stringify(payload));
    });
  }

  on(fn) {
    this.listeners.push(fn);
  }
}

function sleep(ms) {
  return new Promise((r) => setTimeout(r, ms));
}

async function launchChrome() {
  const profile = await mkdtemp(path.join(tmpdir(), 'ee-ui-test-'));
  const child = spawn(CHROME, [
    '--headless=new', '--remote-debugging-port=0', `--user-data-dir=${profile}`, '--no-first-run', '--no-default-browser-check',
    '--disable-extensions', '--disable-background-networking', '--disable-component-update', '--disable-sync', '--mute-audio',
    '--window-size=1280,900', 'about:blank',
  ], { stdio: ['ignore', 'ignore', 'pipe'] });
  const endpoint = await new Promise((resolve, reject) => {
    let buffer = '';
    const timer = setTimeout(() => reject(new Error('Chrome did not announce a DevTools endpoint within 20 s')), 20000);
    child.stderr.on('data', (chunk) => {
      buffer += chunk.toString();
      const m = /DevTools listening on (ws:\/\/\S+)/.exec(buffer);
      if (m) {
        clearTimeout(timer);
        resolve(m[1]);
      }
    });
    child.on('exit', (code) => {
      clearTimeout(timer);
      reject(new Error(`Chrome exited early (code ${code})`));
    });
  });
  const ws = new WebSocket(endpoint);
  await new Promise((resolve, reject) => {
    ws.addEventListener('open', resolve, { once: true });
    ws.addEventListener('error', () => reject(new Error('could not connect to the DevTools endpoint')), { once: true });
  });
  const cdp = new Session(ws);
  const { targetId } = await cdp.send('Target.createTarget', { url: 'about:blank' });
  const { sessionId } = await cdp.send('Target.attachToTarget', { targetId, flatten: true });
  cdp.sessionId = sessionId;
  const close = async () => {
    try {
      ws.close();
    } catch {
      // already closed
    }
    child.kill('SIGTERM');
    await sleep(300);
    await rm(profile, { recursive: true, force: true }).catch(() => {});
  };
  return { cdp, close };
}

// ---------------------------------------------------------------- page driver

const KEYS = {
  Tab: { key: 'Tab', code: 'Tab', vk: 9 },
  Enter: { key: 'Enter', code: 'Enter', vk: 13, text: '\r' },
  Space: { key: ' ', code: 'Space', vk: 32, text: ' ' },
  Escape: { key: 'Escape', code: 'Escape', vk: 27 },
  End: { key: 'End', code: 'End', vk: 35 },
  Home: { key: 'Home', code: 'Home', vk: 36 },
  ArrowLeft: { key: 'ArrowLeft', code: 'ArrowLeft', vk: 37 },
  ArrowUp: { key: 'ArrowUp', code: 'ArrowUp', vk: 38 },
  ArrowRight: { key: 'ArrowRight', code: 'ArrowRight', vk: 39 },
  ArrowDown: { key: 'ArrowDown', code: 'ArrowDown', vk: 40 },
};

class Page {
  constructor(cdp) {
    this.cdp = cdp;
    this.problems = []; // console errors, uncaught exceptions, CSP violations, failed loads
    this.external = []; // requests that left the dashboard origin
    cdp.on((msg) => {
      const p = msg.params || {};
      if (msg.method === 'Runtime.consoleAPICalled' && (p.type === 'error' || p.type === 'assert')) {
        this.problems.push(`console.${p.type}: ${(p.args || []).map((a) => a.value ?? a.description ?? '').join(' ')}`);
      } else if (msg.method === 'Runtime.exceptionThrown') {
        const d = p.exceptionDetails || {};
        this.problems.push(`exception: ${(d.exception && d.exception.description) || d.text}`);
      } else if (msg.method === 'Log.entryAdded' && p.entry && p.entry.level === 'error') {
        this.problems.push(`${p.entry.source}: ${p.entry.text}${p.entry.url ? ` (${p.entry.url})` : ''}`);
      } else if (msg.method === 'Fetch.requestPaused') {
        this.answerPaused(p);
      } else if (msg.method === 'Network.requestWillBeSent') {
        const url = p.request.url;
        if (!url.startsWith(`${BASE}/`) && !/^(data|about|blob):/.test(url)) this.external.push(url);
      }
    });
  }

  async init() {
    for (const domain of ['Page', 'Runtime', 'Log', 'Network']) await this.cdp.send(`${domain}.enable`);
    await this.cdp.send('Network.setCacheDisabled', { cacheDisabled: true });
  }

  async viewport(vp) {
    await this.cdp.send('Emulation.setDeviceMetricsOverride', { width: vp.width, height: vp.height, deviceScaleFactor: 1, mobile: vp.mobile });
  }

  async colorScheme(value) {
    await this.cdp.send('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-color-scheme', value }] });
  }

  async eval(expression) {
    const res = await this.cdp.send('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true });
    if (res.exceptionDetails) {
      throw new Error(`evaluate failed: ${(res.exceptionDetails.exception && res.exceptionDetails.exception.description) || res.exceptionDetails.text}`);
    }
    return res.result.value;
  }

  async waitFor(expression, what, timeout = 10000) {
    const end = Date.now() + timeout;
    for (;;) {
      const value = await this.eval(expression).catch(() => null);
      if (value) return value;
      if (Date.now() > end) throw new Error(`timed out waiting for ${what || expression}`);
      await sleep(40);
    }
  }

  /** The route on screen is the one in the address, and nothing is loading. */
  async settled() {
    await this.waitFor(`(() => {
      const m = document.getElementById('main');
      return Boolean(m && !m.hasAttribute('aria-busy') && m.dataset.route === location.hash);
    })()`, 'the view to render');
    // Charts draw on the next animation frame after they are attached.
    await this.eval(`Promise.race([
      new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true)))),
      new Promise((r) => setTimeout(() => r(false), 1000)),
    ])`);
  }

  /**
   * Rewrites the JSON of API answers before the page reads them. Used to exercise shapes the running data
   * set may not contain (withheld months, repositories and team rows), whatever the role of the session.
   */
  async intercept(rewrite) {
    this.rewrite = rewrite;
    await this.cdp.send('Fetch.enable', { patterns: [{ urlPattern: `${BASE}/api/*`, requestStage: 'Response' }] });
  }

  async stopIntercept() {
    this.rewrite = null;
    await this.cdp.send('Fetch.disable');
  }

  async answerPaused(p) {
    const { requestId } = p;
    try {
      if (!this.rewrite || p.responseStatusCode !== 200) {
        await this.cdp.send('Fetch.continueRequest', { requestId });
        return;
      }
      const { body, base64Encoded } = await this.cdp.send('Fetch.getResponseBody', { requestId });
      const url = new URL(p.request.url);
      const json = JSON.parse(base64Encoded ? Buffer.from(body, 'base64').toString('utf8') : body);
      const out = this.rewrite(url.pathname, json, url.searchParams);
      await this.cdp.send('Fetch.fulfillRequest', {
        requestId, responseCode: 200,
        responseHeaders: (p.responseHeaders || []).filter((hd) => hd.name.toLowerCase() !== 'content-length'),
        body: Buffer.from(JSON.stringify(out)).toString('base64'),
      });
    } catch {
      await this.cdp.send('Fetch.continueRequest', { requestId }).catch(() => {});
    }
  }

  /** Loads a route in a new document, so nothing the page fetched before is reused. */
  async fresh(hashOrPath) {
    await this.cdp.send('Page.navigate', { url: 'about:blank' });
    await this.waitFor("location.href === 'about:blank'", 'a blank document');
    await this.goto(hashOrPath);
  }

  async goto(hashOrPath) {
    await this.cdp.send('Page.navigate', { url: `${BASE}${hashOrPath}` });
    await this.waitFor("document.readyState === 'complete'", 'the document to load');
    await this.settled();
  }

  async reload() {
    await this.cdp.send('Page.reload', { ignoreCache: true });
    await sleep(100);
    await this.waitFor("document.readyState === 'complete'", 'the document to reload');
    await this.settled();
  }

  async press(name, { shift = false } = {}) {
    const k = KEYS[name];
    const base = { key: k.key, code: k.code, windowsVirtualKeyCode: k.vk, nativeVirtualKeyCode: k.vk, modifiers: shift ? 8 : 0 };
    await this.cdp.send('Input.dispatchKeyEvent', { type: k.text ? 'keyDown' : 'rawKeyDown', ...base, ...(k.text ? { text: k.text, unmodifiedText: k.text } : {}) });
    await this.cdp.send('Input.dispatchKeyEvent', { type: 'keyUp', ...base });
  }

  async type(text) {
    for (const ch of text) {
      const vk = ch.toUpperCase().charCodeAt(0);
      const base = { key: ch, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk };
      await this.cdp.send('Input.dispatchKeyEvent', { type: 'keyDown', ...base, text: ch, unmodifiedText: ch });
      await this.cdp.send('Input.dispatchKeyEvent', { type: 'keyUp', ...base });
    }
  }

  /** Presses Tab until the focused element matches the selector. */
  async tabTo(selector, { max = 400, shift = false } = {}) {
    const q = JSON.stringify(selector);
    for (let i = 0; i < max; i += 1) {
      if (await this.eval(`Boolean(document.activeElement && document.activeElement.matches(${q}))`)) return;
      await this.press('Tab', { shift });
    }
    if (await this.eval(`Boolean(document.activeElement && document.activeElement.matches(${q}))`)) return;
    throw new Error(`could not reach ${selector} with the Tab key`);
  }

  /** Puts keyboard focus back at the top of the document (as after a page load). */
  async focusTop() {
    await this.eval('(document.activeElement && document.activeElement.blur(), window.getSelection().removeAllRanges(), true)');
  }

  async overflow() {
    return this.eval('({ scroll: document.documentElement.scrollWidth, inner: window.innerWidth })');
  }

  async shot(name) {
    const { cssContentSize } = await this.cdp.send('Page.getLayoutMetrics');
    const { data } = await this.cdp.send('Page.captureScreenshot', {
      format: 'png', captureBeyondViewport: true,
      clip: { x: 0, y: 0, width: Math.ceil(cssContentSize.width), height: Math.min(Math.ceil(cssContentSize.height), 12000), scale: 1 },
    });
    await writeFile(path.join(SHOTS, `${name}.png`), Buffer.from(data, 'base64'));
  }

  /** Screenshot of the current viewport only (what a reader sees without scrolling). */
  async fold(name) {
    const { data } = await this.cdp.send('Page.captureScreenshot', { format: 'png' });
    await writeFile(path.join(SHOTS, `${name}.png`), Buffer.from(data, 'base64'));
  }
}

// ---------------------------------------------------------------- API expectations

async function getJSON(pathAndQuery) {
  const res = await fetch(`${BASE}${pathAndQuery}`, { headers: { Accept: 'application/json' } });
  if (!res.ok) throw new Error(`${pathAndQuery} answered ${res.status}`);
  return res.json();
}

function dataThroughText(cutoff) {
  const d = new Date(cutoff);
  const p = (n) => String(n).padStart(2, '0');
  return `${d.getUTCFullYear()}-${p(d.getUTCMonth() + 1)}-${p(d.getUTCDate())} ${p(d.getUTCHours())}:${p(d.getUTCMinutes())} UTC`;
}

function monthLabel(ym) {
  const names = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];
  return `${names[Number(ym.slice(5, 7)) - 1]} ${ym.slice(0, 4)}`;
}

/** Finds, through the API only, the people the personal-view checks need. */
async function findPeople(meta, tree) {
  const leaves = tree.filter((n) => n.descendants === 0);
  if (meta.role === 'viewer') return { partlyHidden: null, silent: null, leaf: leaves[0] || null }; // individual views are restricted
  let partlyHidden = null;
  for (const n of leaves) {
    const v = await getJSON(`/api/scope?node=${n.id}`);
    const states = (v.groups || []).map((g) => g.state);
    if (states.includes('hidden') && states.includes('visible')) {
      partlyHidden = { node: n, groups: v.groups };
      break;
    }
  }
  let silent = null;
  const quiet = leaves.filter((n) => n.activity === 'none').concat(leaves.filter((n) => n.activity !== 'none'));
  const filters = ['', ...meta.repos.map((r) => `&repos=${r.id}`), ...meta.months.map((m) => `&from=${m}&to=${m}`)];
  outer: for (const n of quiet.slice(0, 12)) {
    for (const f of filters) {
      const v = await getJSON(`/api/scope?node=${n.id}${f}`);
      if ((v.groups || []).length === 3 && v.groups.every((g) => g.state === 'hidden')) {
        silent = { node: n, filter: f };
        break outer;
      }
    }
  }
  return { partlyHidden, silent, leaf: leaves[0] || null };
}

// ---------------------------------------------------------------- the checks, per viewport

async function runViewport(page, vp, ctx) {
  const { meta, tree, people } = ctx;
  const tag = (name) => `[${vp.width}] ${name}`;
  const shot = (name) => page.shot(`${vp.width}-${name}`);
  const noOverflow = async (where) => {
    const o = await page.overflow();
    check(tag(`no horizontal page overflow: ${where}`), o.scroll <= o.inner + 1, `scrollWidth ${o.scroll} > innerWidth ${o.inner}`);
  };
  const problemsBefore = page.problems.length;
  const externalBefore = page.external.length;
  const viewer = meta.role === 'viewer';
  // The browser logs an expected 4xx answer as a failed load; those entries are not console errors of the page.
  const refusals = [];
  const expectingRefusal = async (apiPath, fn) => {
    refusals.push(apiPath);
    await fn();
  };
  const unexpected = (text) => !(/status of 40[03]/.test(text) && refusals.some((apiPath) => text.includes(apiPath)));
  const STATE_LABEL = { excluded: 'Excluded root', none: 'No recorded activity', review_only: 'Review only', restricted: 'Restricted' };
  const root = meta.root;
  const lastMonth = meta.months[meta.months.length - 1];

  await page.viewport(vp);
  await page.colorScheme('light');

  // ---- default screen
  await step(tag('default screen renders'), async () => {
    await page.goto('/classic');
    const s = await page.eval(`(() => {
      const text = (sel) => { const el = document.querySelector(sel); return el ? el.textContent.trim() : null; };
      const visible = (sel) => { const el = document.querySelector(sel); return Boolean(el && el.getClientRects().length); };
      return {
        title: text('#scope-title'),
        through: text('#data-through'),
        throughVisible: visible('#data-through'),
        from: document.querySelector('#period-from') && document.querySelector('#period-from').value,
        to: document.querySelector('#period-to') && document.querySelector('#period-to').value,
        periodVisible: visible('#period-from') && visible('#period-to'),
        crumbs: [...document.querySelectorAll('.crumbs li')].map((li) => li.textContent.trim()),
        metric: document.querySelector('#metric-select') && document.querySelector('#metric-select').value,
        metricOptions: [...document.querySelectorAll('#metric-select option')].map((o) => o.value),
        stats: [...document.querySelectorAll('#summary .stat')].map((el) => ({
          key: el.dataset.stat,
          figure: (el.querySelector('.figure, .na') || {}).textContent || '',
          unit: (el.querySelector('.unit') || {}).textContent || '',
          den: (el.querySelector('.stat-den') || {}).textContent || '',
        })),
        headcount: text('[data-fact="headcount"] dd'),
        repos: text('[data-fact="repos"] dd'),
        treeIds: [...document.querySelectorAll('[data-node-id]')].map((li) => Number(li.dataset.nodeId)),
        treeNames: [...document.querySelectorAll('.tree-name')].map((el) => el.textContent),
        navLinks: visible('#nav-links'),
        navSelect: visible('#nav-select'),
        mtdBadge: visible('#mtd-badge') ? text('#mtd-badge') : null,
        chartMtd: [...document.querySelectorAll('.chart-svg .mtd-label')].map((el) => el.textContent),
        hatched: document.querySelectorAll('.chart-svg path.bar.mtd').length,
        legend: text('.legend'),
        columns: document.querySelectorAll('.chart-svg path.bar').length,
        axisTitle: text('.chart-svg .axis-title'),
        footer: text('.site-footer'),
        methodology: Boolean(document.querySelector('.site-footer a[href="/methodology"]')),
        headerLinks: {
          methodology: visible('.site-header .page-links a.method-link[href="/methodology"]'),
          current: text('.site-header .view-switch a[aria-current="page"]'),
          minimal: visible('.site-header .view-switch a[href^="/"]#to-minimal'),
        },
        statHelp: document.querySelectorAll('#summary .stat dt .help').length,
        trendHelp: Boolean(document.querySelector('#trend-title + .help')),
      };
    })()`);
    check(tag('selected scope name is shown'), s.title === root.name, `got ${s.title}`);
    check(tag('breadcrumb shows the root'), s.crumbs.length === 1 && s.crumbs[0] === root.name, JSON.stringify(s.crumbs));
    check(tag('data-through text is visible'), s.throughVisible && s.through === `Data through ${dataThroughText(meta.cutoff)}`, `got ${s.through}`);
    check(tag('period controls show inception to cutoff'), s.periodVisible && s.from === meta.months[0] && s.to === lastMonth, `${s.from}..${s.to}`);
    check(tag('one metric selector with the monthly measures'), s.metric === 'net_per_pm' && ['commits', 'commit_people', 'commits_per_pm', 'added', 'removed', 'net',
      'added_per_pm', 'removed_per_pm', 'net_per_pm', 'prs_authored', 'prs_completed', 'prs_merged', 'participations', 'approvals', 'comments',
      'revisions_per_pr', 'one_revision_pct', 'cycle_median_seconds'].every((k) => s.metricOptions.includes(k)), JSON.stringify(s.metricOptions));
    const keys = s.stats.map((x) => x.key);
    check(tag('four summary figures'), ['net_per_pm', 'revisions_per_pr', 'prs_completed', 'participations'].every((k) => keys.includes(k)) && s.stats.length === 4, JSON.stringify(keys));
    check(tag('summary figures carry units and denominators'), s.stats.length > 0 && s.stats.every((x) => x.figure.trim() && x.unit.trim() && x.den.trim()), JSON.stringify(s.stats));
    const completed = s.stats.find((x) => x.key === 'prs_completed');
    check(tag('PRs completed matches the API'), completed && Number(completed.figure.replace(/,/g, '')) === ctx.rootScope.summary.prs_completed, completed && completed.figure);
    check(tag('headcount and repository counts'), s.headcount === `${ctx.rootScope.headcount} people` && s.repos === `${ctx.rootScope.repos_active} active / ${ctx.rootScope.repos_discovered} discovered`, `${s.headcount} | ${s.repos}`);
    const ids = new Set(s.treeIds);
    check(tag('tree holds every person from /api/tree'), s.treeIds.length === tree.length && tree.every((n) => ids.has(n.id)) && tree.every((n) => s.treeNames.includes(n.name)), `${s.treeIds.length} of ${tree.length}`);
    if (vp.mobile) check(tag('narrow layout: navigation is a select'), s.navSelect && !s.navLinks, `select ${s.navSelect}, links ${s.navLinks}`);
    else check(tag('wide layout: navigation links'), s.navLinks && !s.navSelect, `select ${s.navSelect}, links ${s.navLinks}`);
    check(tag('month-to-date badge in the filter bar'), Boolean(s.mtdBadge) && /month-to-date/.test(s.mtdBadge) && s.mtdBadge.includes(monthLabel(meta.partial_month)), `got ${s.mtdBadge}`);
    check(tag('month-to-date column is hatched and labelled MTD'), s.chartMtd.includes('MTD') && s.hatched >= 1 && /month-to-date/.test(s.legend || ''), JSON.stringify([s.chartMtd, s.hatched, s.legend]));
    check(tag('trend chart drawn with a unit on its axis'), s.columns >= 2 && Boolean(s.axisTitle), `${s.columns} columns, axis "${s.axisTitle}"`);
    check(tag('header: Minimal | Detailed switch and the Methodology link'), s.headerLinks.methodology && s.headerLinks.minimal && s.headerLinks.current === 'Detailed', JSON.stringify(s.headerLinks));
    check(tag('summary figures and the trend title carry a "?" explanation'), s.statHelp === s.stats.length && s.trendHelp, `${s.statHelp} of ${s.stats.length}, trend ${s.trendHelp}`);
    check(tag('footer links methodology and names the run'), s.methodology && s.footer.includes(`Run ${meta.run_id}`) && s.footer.includes(meta.version) && s.footer.includes(meta.config_hash), s.footer);
    await noOverflow('default screen');
    await page.fold(`${vp.width}-org-default-fold`);
    await shot('org-default');
  });

  // ---- N/A with its reason
  await step(tag('an N/A exposes its reason'), async () => {
    const r = await page.eval(`(() => {
      for (const el of document.querySelectorAll('main .na[title]')) {
        if (!/^N\\/A/.test(el.textContent.trim()) || !el.title) continue;
        const scope = el.closest('.card') || document;
        const notes = [...scope.querySelectorAll('.notes li')].map((li) => li.textContent);
        const visibleReason = notes.some((t) => t.includes(el.title)) || (el.closest('.stat') && el.closest('.stat').textContent.includes(el.title));
        if (visibleReason) return { title: el.title, sr: (el.querySelector('.sr-only') || {}).textContent || '' };
      }
      return null;
    })()`);
    check(tag('N/A has a title and a visible reason'), r && r.title.length > 3 && r.sr.includes(r.title), JSON.stringify(r));
  });

  // ---- organisation tree by keyboard
  await step(tag('tree keyboard operation'), async () => {
    await page.focusTop();
    if (vp.mobile) {
      await page.tabTo('#tree-panel > summary');
      await page.press('Enter');
      await page.waitFor("document.querySelector('#tree-panel').open === true", 'the organisation panel to open');
      check(tag('narrow layout: tree is a collapsible panel'), true);
    }
    await page.tabTo('[data-fk="tree-expand-all"]');
    await page.press('Enter');
    const visible = await page.eval("[...document.querySelectorAll('a.tree-node')].filter((a) => a.getClientRects().length).length");
    check(tag('expand all shows every person'), visible === tree.length, `${visible} of ${tree.length} visible`);
    await page.tabTo(`[data-fk="tree-${root.id}"]`);
    await page.press('ArrowLeft');
    const collapsed = await page.eval(`document.querySelector('[data-fk="toggle-${root.id}"]').getAttribute('aria-expanded')`);
    await page.press('ArrowRight');
    const expanded = await page.eval(`document.querySelector('[data-fk="toggle-${root.id}"]').getAttribute('aria-expanded')`);
    check(tag('arrow keys collapse and expand a node (aria-expanded)'), collapsed === 'false' && expanded === 'true', `${collapsed} → ${expanded}`);
    await page.press('ArrowDown');
    const first = tree.find((n) => n.parent === root.id);
    const focused = await page.eval('document.activeElement.dataset.fk');
    check(tag('arrow down moves to the next person'), focused === `tree-${first.id}`, `focus on ${focused}`);
    const stops = await page.eval("document.querySelectorAll('.tree a.tree-node[tabindex=\"0\"], .tree button:not([tabindex=\"-1\"])').length");
    check(tag('the tree is a single tab stop'), stops === 1, `${stops} tab stops`);
    await page.tabTo('[data-fk="tree-collapse-all"]', { shift: true });
    await page.press('Enter');
    const after = await page.eval("[...document.querySelectorAll('a.tree-node')].filter((a) => a.getClientRects().length).length");
    check(tag('collapse all folds the tree'), after < tree.length && after >= 1, `${after} visible`);
    await page.tabTo('#tree-search', { shift: true });
    const needle = tree[tree.length - 1].name.split(' ')[0];
    await page.type(needle);
    const expected = tree.filter((n) => `${n.name} ${n.title}`.toLowerCase().includes(needle.toLowerCase())).length;
    const found = await page.eval("({ matches: document.querySelectorAll('.tree-item.is-match').length, status: document.querySelector('.tree-status').textContent })");
    check(tag('tree search finds people by name'), found.matches === expected && expected > 0 && /match/.test(found.status), JSON.stringify(found));
    for (let i = 0; i < needle.length; i += 1) await page.cdp.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Backspace', code: 'Backspace', windowsVirtualKeyCode: 8, nativeVirtualKeyCode: 8 });
    await noOverflow('tree expanded');
    if (vp.mobile) await shot('org-tree-open');
  });

  // ---- change the trend metric with the keyboard
  await step(tag('change the trend metric by keyboard'), async () => {
    await page.goto('/classic#/org');
    await page.focusTop();
    await page.tabTo('#metric-select');
    await page.type('Commits');
    await page.waitFor("location.hash.includes('metric=commits')", 'the metric to change', 3000);
    await page.settled();
    const s = await page.eval(`({
      title: document.querySelector('#trend-title').textContent,
      axis: document.querySelector('.chart-svg .axis-title').textContent,
      value: document.querySelector('#metric-select').value,
      focus: document.activeElement && document.activeElement.id,
      reports: document.querySelector('#reports-measure').textContent,
    })`);
    check(tag('metric selector drives the trend'), s.value === 'commits' && s.title === 'Commits' && s.axis === 'commits', JSON.stringify(s));
    check(tag('focus stays on the metric selector'), s.focus === 'metric-select', `focus on ${s.focus}`);
    check(tag('direct-report comparison follows the selected measure'), s.reports === 'Commits', s.reports);
  });

  // ---- compare two teams
  await step(tag('compare two teams'), async () => {
    const t = await page.eval(`(() => {
      const table = document.querySelector('#table-team');
      if (!table) return null;
      return {
        head: table.querySelector('thead th[data-col="value"]').textContent,
        rows: [...table.querySelectorAll('tbody tr[data-row^="report-"]')].map((tr) => ({
          name: tr.querySelector('th').textContent, v: tr.querySelector('td[data-col="value"]').dataset.v, visible: tr.getClientRects().length > 0,
          bar: Boolean(tr.querySelector('.hbar-fill')),
        })),
        states: [...table.querySelectorAll('.chip.state')].map((c) => c.textContent),
      };
    })()`);
    const reports = ctx.rootScope.team.filter((r) => r.kind === 'report');
    const ok = t && t.rows.length === reports.length && t.rows.length >= 2
      && t.rows.every((r, i) => r.visible && Number(r.v) === reports[i].commits && r.name.includes(reports[i].node.name));
    check(tag('two direct-report rows show the same measure'), ok && /Commits/.test(t.head) && /commits/.test(t.head), JSON.stringify(t));
    const ownState = STATE_LABEL[ctx.rootScope.team.find((r) => r.kind === 'own').state];
    check(tag(`row states are explicit (${ownState || 'active'})`), t && (!ownState || t.states.includes(ownState)), JSON.stringify(t && t.states));
  });

  // ---- select a month, inspect its rows, clear it
  let month = '';
  await step(tag('select a month by keyboard'), async () => {
    await page.focusTop();
    await page.tabTo('button.chart-hit');
    const start = await page.eval('document.activeElement.dataset.month');
    check(tag('the chart is one tab stop, starting on the latest month'), start === lastMonth, `started on ${start}`);
    for (let i = 0; i < 3; i += 1) await page.press('ArrowLeft');
    month = await page.eval('document.activeElement.dataset.month');
    await page.press('Enter');
    await page.waitFor(`location.hash.includes('month=${month}')`, 'the month to be selected', 3000);
    await page.settled();
    const expected = await getJSON(`/api/month?month=${month}`);
    const d = await page.eval(`(() => {
      const sec = document.querySelector('#month-detail');
      if (!sec) return null;
      const team = document.querySelector('#table-mteam');
      const cell = (tr, col) => Number(tr.querySelector('[data-col="' + col + '"]').dataset.v);
      const parts = [...team.querySelectorAll('tbody tr[data-row]')];
      const total = team.querySelector('tfoot tr');
      const repos = document.querySelector('#table-mrepos');
      return {
        heading: sec.querySelector('h2').textContent,
        kinds: parts.map((tr) => tr.dataset.row),
        partCommits: parts.map((tr) => cell(tr, 'commits')),
        totalCommits: cell(total, 'commits'),
        partNet: parts.map((tr) => cell(tr, 'net')),
        totalNet: cell(total, 'net'),
        columns: [...team.querySelectorAll('thead th')].map((th) => th.dataset.col),
        repoRows: repos ? repos.querySelectorAll('tbody tr[data-row]').length : 0,
        repoCommits: repos ? [...repos.querySelectorAll('tbody tr[data-row]')].map((tr) => cell(tr, 'commits')) : [],
        repoColumns: repos ? [...repos.querySelectorAll('thead th')].map((th) => th.dataset.col) : [],
        pressed: document.querySelector('button.chart-hit[aria-pressed="true"]') && document.querySelector('button.chart-hit[aria-pressed="true"]').dataset.month,
        focus: document.activeElement && document.activeElement.dataset.month,
        monthColumn: Boolean(document.querySelector('#table-team thead th[data-col="month"]')),
      };
    })()`);
    check(tag('month and team detail opens'), d && d.heading.includes(monthLabel(month)), JSON.stringify(d && d.heading));
    const sum = (xs) => xs.reduce((a, b) => a + b, 0);
    const apiTotal = expected.team.find((r) => r.kind === 'total');
    check(tag('month detail: own work, direct reports and a total'), d && d.kinds[0] === 'own' && d.kinds.filter((k) => k.startsWith('report-')).length === expected.team.filter((r) => r.kind === 'report').length, JSON.stringify(d && d.kinds));
    // Rows withheld from the viewer role carry no figures; the total must still match the API.
    const withheld = expected.team.some((r) => r.state === 'restricted');
    check(tag('month total equals the sum of its parts (commits)'), d && (withheld || sum(d.partCommits) === d.totalCommits) && d.totalCommits === apiTotal.commits, d && `${d.partCommits.join('+')} vs ${d.totalCommits} (API ${apiTotal.commits})`);
    check(tag('month total equals the sum of its parts (net LOC)'), d && (withheld || sum(d.partNet) === d.totalNet) && d.totalNet === apiTotal.added - apiTotal.removed, d && `${d.partNet.join('+')} vs ${d.totalNet}`);
    check(tag('month detail columns'), d && ['revisions_per_pr', 'commits', 'prs_merged', 'prs_completed', 'participations', 'approvals', 'comments', 'net'].every((c) => d.columns.includes(c)), JSON.stringify(d && d.columns));
    check(tag('month repository breakdown reconciles'), d && d.repoRows === expected.repos.length && sum(d.repoCommits) === apiTotal.commits && ['commits', 'prs_merged', 'participations'].every((c) => d.repoColumns.includes(c)), JSON.stringify(d && [d.repoRows, d.repoCommits]));
    check(tag('selected month is marked and keeps focus'), d && d.pressed === month && d.focus === month, d && `${d.pressed} / ${d.focus}`);
    check(tag('direct-report comparison gains the month column'), d && d.monthColumn, '');
    await noOverflow('month detail');
    await shot('org-month');
  });

  await step(tag('clear the month by keyboard'), async () => {
    await page.press('Enter'); // focus is still on the selected month: pressing again clears it
    await page.waitFor("!location.hash.includes('month=')", 'the month to be cleared', 3000);
    await page.settled();
    const gone = await page.eval("!document.querySelector('#month-detail') && !document.querySelector('button.chart-hit[aria-pressed=\"true\"]')");
    check(tag('pressing the month again clears it'), gone, 'month detail still shown');

    // The same through the table equivalent of the chart.
    await page.tabTo('[data-fk="trend-table-toggle"]');
    await page.press('Enter');
    await page.settled();
    const rows = await page.eval(`(() => {
      const box = document.querySelector('#trend-table');
      return { shown: !box.hidden, rows: box.querySelectorAll('tbody tr').length, mtd: box.textContent.includes('month-to-date') };
    })()`);
    check(tag('chart has a table equivalent with every month'), rows.shown && rows.rows === meta.months.length && rows.mtd, JSON.stringify(rows));
    await page.tabTo(`[data-fk="trend-row-${month}"]`);
    await page.press('Enter');
    await page.waitFor(`location.hash.includes('month=${month}')`, 'the month to be selected from the table', 3000);
    await page.settled();
    check(tag('a month can be selected in the table'), await page.eval("Boolean(document.querySelector('#month-detail'))"), '');
    await page.tabTo('[data-fk="month-clear"]');
    await page.press('Enter');
    await page.waitFor("!location.hash.includes('month=')", 'the month to be cleared', 3000);
    await page.settled();
    check(tag('clear button removes the month detail'), await page.eval("!document.querySelector('#month-detail')"), '');
    await shot('org-trend-table');
  });

  // ---- sortable table, aria-sort
  await step(tag('sortable tables'), async () => {
    await page.tabTo('[data-fk="sort-team-value"]');
    await page.press('Enter');
    await page.settled();
    const s = await page.eval(`(() => {
      const table = document.querySelector('#table-team');
      return {
        sort: table.querySelector('th[data-col="value"]').getAttribute('aria-sort'),
        values: [...table.querySelectorAll('tbody tr[data-row^="report-"] td[data-col="value"]')].map((td) => Number(td.dataset.v)),
        hash: location.hash,
        focus: document.activeElement && document.activeElement.dataset.fk,
      };
    })()`);
    const sorted = [...s.values].sort((a, b) => b - a);
    check(tag('sorting sets aria-sort and reorders rows'), s.sort === 'descending' && JSON.stringify(s.values) === JSON.stringify(sorted) && s.hash.includes('sort=team.value.d') && s.focus === 'sort-team-value', JSON.stringify(s));
  });

  // ---- drill into a direct report
  await step(tag('drill into a direct report'), async () => {
    const target = ctx.rootScope.team.find((r) => r.kind === 'report').node;
    await page.goto('/classic#/org?metric=commits');
    await page.focusTop();
    await page.tabTo(`[data-fk="drill-${target.id}"]`);
    await page.press('Enter');
    await page.waitFor(`location.hash.includes('node=${target.id}')`, 'the drill-in navigation', 3000);
    await page.settled();
    const s = await page.eval(`({
      title: document.querySelector('#scope-title').textContent,
      crumbs: [...document.querySelectorAll('.crumbs li')].map((li) => li.textContent.trim()),
      current: (document.querySelector('.tree-node[aria-current="true"] .tree-name') || {}).textContent,
      rows: [...document.querySelectorAll('#table-team tbody tr[data-row^="report-"]')].length,
      mode: document.querySelector('#mode-team').getAttribute('aria-pressed'),
      modeVisible: document.querySelector('#mode-team').getClientRects().length > 0,
      metric: document.querySelector('#metric-select').value,
    })`);
    check(tag('drill-in opens the report subtree'), s.title === target.name && s.metric === 'commits', JSON.stringify(s));
    check(tag('breadcrumbs update'), s.crumbs.length === 2 && s.crumbs[0] === root.name && s.crumbs[1] === target.name, JSON.stringify(s.crumbs));
    check(tag('tree highlights the selected node'), s.current === target.name, `${s.current}`);
    if (viewer) check(tag('own-work toggle is not offered to the viewer role'), !s.modeVisible, '');
    else check(tag('team / own-work toggle offered for a manager'), s.modeVisible && s.mode === 'true', JSON.stringify([s.modeVisible, s.mode]));
    check(tag('two teams can be compared below the drill-in'), s.rows >= 2, `${s.rows} report rows`);
    await noOverflow('drilled-in subtree');
    await shot('org-drill');

    // Own work of that manager through the mode toggle.
    await page.focusTop();
    if (!viewer) {
      await page.tabTo('#mode-self');
      await page.press('Enter');
      await page.waitFor("location.hash.includes('mode=self')", 'own-work mode', 3000);
      await page.settled();
      const own = await page.eval(`({ pressed: document.querySelector('#mode-self').getAttribute('aria-pressed'), reports: Boolean(document.querySelector('#table-team')), head: document.querySelector('[data-fact="headcount"] dd').textContent })`);
      check(tag('own-work mode is a personal view'), own.pressed === 'true' && !own.reports && own.head === '1 person', JSON.stringify(own));
    }
    await page.tabTo('.crumbs a', { shift: !viewer });
    await page.press('Enter');
    await page.waitFor("!location.hash.includes('node=')", 'breadcrumb navigation', 3000);
    await page.settled();
    check(tag('breadcrumb link returns to the root'), (await page.eval("document.querySelector('#scope-title').textContent")) === root.name, '');
  });

  // ---- repositories: expand a row
  await step(tag('repository row expands'), async () => {
    const repo = ctx.rootScope.repos[0];
    await page.goto('/classic#/org');
    await page.focusTop();
    await page.tabTo(`[data-fk="repo-${repo.repo_id}"]`);
    await page.press('Enter');
    await page.waitFor(`location.hash.includes('repo=${repo.repo_id}')`, 'the repository row to open', 3000);
    await page.settled();
    const s = await page.eval(`(() => {
      const d = document.querySelector('.repo-detail');
      if (!d) return null;
      return {
        text: d.querySelector('.facts').textContent,
        seriesRows: d.querySelectorAll('table.series tbody tr').length,
        seriesCols: d.querySelectorAll('table.series thead th').length,
        expanded: document.querySelector('[data-fk="repo-${repo.repo_id}"]').getAttribute('aria-expanded'),
        columns: [...document.querySelectorAll('#table-repos > thead th')].map((th) => th.dataset.col),
      };
    })()`);
    check(tag('repository table columns'), s && ['commits', 'prs_merged', 'participations', 'people', 'coverage', 'tests', 'pass'].every((c) => s.columns.includes(c)), JSON.stringify(s && s.columns));
    check(tag('expanded repository shows refs, inference, LOC concentration and coverage'), s && s.expanded === 'true'
      && ['Default ref', 'Contribution ref', 'Branch inference', 'LOC concentration', 'LOC coverage'].every((k) => s.text.includes(k)) && s.text.includes(repo.default_ref), s && s.text);
    check(tag('expanded repository shows its monthly series'), s && s.seriesRows === 3 && s.seriesCols === meta.months.length + 1, s && `${s.seriesRows} x ${s.seriesCols}`);
    await noOverflow('repository detail');
    await shot('org-repo-open');
  });

  // ---- personal views
  if (viewer) {
    await step(tag('individual views are restricted for the viewer role'), async () => {
      await expectingRefusal(`/api/scope?node=${people.leaf.id}`, async () => {
        await page.goto(`/classic#/org?node=${people.leaf.id}`);
      });
      const s = await page.eval(`({
        error: (document.querySelector('main .error') || {}).textContent || '',
        title: document.querySelector('#scope-title').textContent,
        tree: document.querySelectorAll('[data-node-id]').length,
        stats: document.querySelectorAll('.org-main .stat').length,
      })`);
      check(tag('a restricted individual view says which role it needs'), /Restricted/.test(s.error) && /people role/.test(s.error) && s.stats === 0, JSON.stringify(s));
      check(tag('restricted person stays in the tree'), s.title === people.leaf.name && s.tree === tree.length, JSON.stringify(s));
      await noOverflow('restricted individual view');
      await shot('org-restricted');
    });
  }

  if (!viewer) await step(tag('personal view with a hidden group'), async () => {
    if (!people.partlyHidden) throw new Error('the API offers no person with a hidden and a visible group');
    const { node, groups } = people.partlyHidden;
    await page.goto(`/classic#/org?node=${node.id}`);
    const s = await page.eval(`({
      title: document.querySelector('#scope-title').textContent,
      blocks: [...document.querySelectorAll('.group-block')].map((b) => [b.dataset.group, b.dataset.state, b.querySelector('h3').textContent]),
      options: [...document.querySelectorAll('#metric-select option')].map((o) => o.value),
      headcount: document.querySelector('[data-fact="headcount"] dd').textContent,
      tree: document.querySelectorAll('[data-node-id]').length,
      teamTable: Boolean(document.querySelector('#table-team')),
      compareKeys: [...document.querySelectorAll('#table-compare tbody tr[data-row]')].map((tr) => tr.dataset.row),
      repoColumns: [...document.querySelectorAll('#table-repos > thead th')].map((th) => th.dataset.col),
    })`);
    const shown = groups.filter((g) => g.state !== 'hidden');
    const hidden = groups.filter((g) => g.state === 'hidden').map((g) => g.key);
    const metricGroup = { commits: 'commits', net_per_pm: 'commits', prs_completed: 'prs', revisions_per_pr: 'prs', participations: 'reviews', approvals: 'reviews' };
    const leaked = s.options.filter((o) => hidden.includes(metricGroup[o]));
    const expectOptions = groups.filter((g) => g.state === 'visible').every((g) => s.options.some((o) => metricGroup[o] === g.key));
    check(tag('personal view shows exactly the non-hidden groups'), s.title === node.name && JSON.stringify(s.blocks.map((b) => b[0])) === JSON.stringify(shown.map((g) => g.key))
      && s.blocks.every((b, i) => b[2] === shown[i].label), JSON.stringify(s.blocks));
    check(tag('hidden group has no metric choices'), leaked.length === 0 && expectOptions, JSON.stringify(s.options));
    const colGroup = { commits: 'commits', prs_merged: 'prs', participations: 'reviews' };
    check(tag('hidden group has no table columns or comparison rows'), !s.repoColumns.some((c) => hidden.includes(colGroup[c]))
      && !(hidden.includes('commits') && s.compareKeys.includes('commits')) && !(hidden.includes('prs') && s.compareKeys.includes('prs_completed')), JSON.stringify([s.repoColumns, s.compareKeys]));
    check(tag('person stays in headcount and tree'), s.headcount === '1 person' && s.tree === tree.length && !s.teamTable, JSON.stringify([s.headcount, s.tree]));
    await noOverflow('personal view');
    await shot('org-personal');
  });

  if (!viewer) await step(tag('personal view without recorded activity'), async () => {
    if (!people.silent) throw new Error('the API offers no person and filter with all three groups hidden');
    const { node, filter } = people.silent;
    await page.goto(`/classic#/org?node=${node.id}${filter}`);
    const s = await page.eval(`({
      line: (document.querySelector('#no-activity') || {}).textContent,
      lines: [...document.querySelectorAll('main *')].filter((el) => el.children.length === 0 && el.textContent.trim() === ${JSON.stringify(NO_ACTIVITY)}).length,
      stats: document.querySelectorAll('.org-main .stat').length,
      selector: Boolean(document.querySelector('#metric-select')),
      tables: document.querySelectorAll('.org-main table').length,
      title: document.querySelector('#scope-title').textContent,
      headcount: document.querySelector('[data-fact="headcount"] dd').textContent,
      inTree: (document.querySelector('.tree-node[aria-current="true"] .tree-name') || {}).textContent,
      tree: document.querySelectorAll('[data-node-id]').length,
    })`);
    check(tag(`single line "${NO_ACTIVITY}"`), s.line === NO_ACTIVITY && s.lines === 1 && s.stats === 0 && !s.selector && s.tables === 0, JSON.stringify(s));
    check(tag('inactive person stays in the tree and headcount'), s.title === node.name && s.inTree === node.name && s.tree === tree.length && s.headcount === '1 person', JSON.stringify(s));
    await noOverflow('no recorded activity');
    await shot('org-no-activity');
  });

  // ---- deep link survives a reload
  await step(tag('deep link and reload'), async () => {
    const node = ctx.rootScope.team.find((r) => r.kind === 'report').node;
    const from = meta.months[Math.min(3, meta.months.length - 1)];
    const to = meta.months[Math.min(8, meta.months.length - 1)];
    const mid = meta.months[Math.min(5, meta.months.length - 1)];
    const repos = ctx.rootScope.repos.slice(0, 2).map((r) => r.repo_id).sort((a, b) => a - b).join(',');
    const hash = `#/org?node=${node.id}&mode=subtree&from=${from}&to=${to}&repos=${repos}&metric=net_per_pm&month=${mid}`;
    const read = () => page.eval(`({
      hash: location.hash,
      title: document.querySelector('#scope-title').textContent,
      from: document.querySelector('#period-from').value, to: document.querySelector('#period-to').value,
      repos: document.querySelector('#repo-count').textContent,
      metric: document.querySelector('#metric-select').value,
      month: (document.querySelector('#month-detail h2') || {}).textContent,
      columns: document.querySelectorAll('.chart-hit').length,
      reset: document.querySelector('#period-reset').getAttribute('aria-disabled') === 'true',
      mtd: document.querySelector('#mtd-badge').getClientRects().length > 0,
    })`);
    await page.goto(`/classic${hash}`);
    const a = await read();
    await page.reload();
    const b = await read();
    const span = meta.months.indexOf(to) - meta.months.indexOf(from) + 1;
    check(tag('deep link restores scope, period, repositories, metric and month'), a.title === node.name && a.from === from && a.to === to && a.repos.startsWith('2 of')
      && a.metric === 'net_per_pm' && a.month && a.month.includes(monthLabel(mid)) && a.columns === span && a.reset === false, JSON.stringify(a));
    check(tag('state survives a reload'), JSON.stringify(a) === JSON.stringify(b) && b.hash === hash, JSON.stringify(b));
    check(tag('no month-to-date badge when the range ends before the partial month'), to >= meta.partial_month || a.mtd === false, `badge shown: ${a.mtd}`);
    await noOverflow('filtered deep link');
    await shot('org-deep-link');

    // Period reset by keyboard.
    await page.focusTop();
    await page.tabTo('#period-reset');
    await page.press('Enter');
    await page.waitFor("!location.hash.includes('from=')", 'the period to reset', 3000);
    await page.settled();
    const c = await read();
    check(tag('period reset returns to inception → cutoff'), c.from === meta.months[0] && c.to === lastMonth && c.reset === true && c.mtd === true, JSON.stringify(c));
  });

  // ---- repository filter by keyboard
  await step(tag('repository filter'), async () => {
    const first = meta.repos[0];
    await page.goto('/classic#/org');
    await page.focusTop();
    await page.tabTo('#repo-summary');
    await page.press('Enter');
    await page.waitFor("document.querySelector('#repo-filter').open === true", 'the repository menu to open', 3000);
    await page.tabTo(`#repo-opt-${first.id}`);
    await page.press('Space');
    await page.waitFor("location.hash.includes('repos=')", 'the repository filter to apply', 3000);
    await page.settled();
    const a = await page.eval(`({
      count: document.querySelector('#repo-count').textContent,
      open: document.querySelector('#repo-filter').open,
      focus: document.activeElement && document.activeElement.id,
      checked: [...document.querySelectorAll('#repo-filter input:checked')].map((i) => Number(i.value)),
      csv: [...document.querySelectorAll('a.csv')].map((x) => x.getAttribute('href')),
      hash: location.hash,
    })`);
    const rest = meta.repos.filter((r) => r.id !== first.id).map((r) => r.id).sort((x, y) => x - y);
    check(tag('repository filter applies with a count chip'), a.count === `${rest.length} of ${meta.repos.length}` && a.hash.includes(`repos=${rest.join(',')}`)
      && JSON.stringify(a.checked.sort((x, y) => x - y)) === JSON.stringify(rest), JSON.stringify(a));
    check(tag('repository menu stays open and keeps focus while filtering'), a.open && a.focus === `repo-opt-${first.id}`, JSON.stringify([a.open, a.focus]));
    check(tag('CSV links carry the same filters'), a.csv.length >= 3 && a.csv.every((href) => href.includes(`repos=${rest.join(',')}`)), JSON.stringify(a.csv));
    await noOverflow('repository menu open');
    await page.fold(`${vp.width}-filter-menu-fold`);
    await page.tabTo('#repo-all', { shift: true });
    const partial = await page.eval("document.querySelector('#repo-all').indeterminate");
    check(tag('select-all box is partly ticked while some repositories are left out'), partial === true, String(partial));
    await page.press('Space');
    await page.waitFor("!location.hash.includes('repos=')", 'the repository filter to reset', 3000);
    await page.settled();

    // Deselect all applies nothing until a repository is ticked; search narrows the list.
    await page.press('Space');
    const none = await page.eval(`({
      hash: location.hash, checked: document.querySelectorAll('#repo-list input:checked').length,
      hint: !document.querySelector('#repo-hint').hidden,
      scroll: getComputedStyle(document.querySelector('#repo-list')).overflowY,
    })`);
    check(tag('deselect all clears the ticks without applying an empty filter'), !none.hash.includes('repos=') && none.checked === 0 && none.hint && none.scroll === 'auto', JSON.stringify(none));
    const target = meta.repos[meta.repos.length - 1];
    await page.tabTo('#repo-search', { shift: true });
    await page.type(target.name.slice(0, Math.min(6, target.name.length)).toLowerCase());
    const found = await page.eval(`[...document.querySelectorAll('#repo-list label.check')].filter((l) => !l.hidden).map((l) => l.querySelector('input').value)`);
    check(tag('repository search narrows the list'), found.includes(String(target.id)) && found.length <= meta.repos.length, JSON.stringify(found));
    await page.tabTo(`#repo-opt-${target.id}`);
    await page.press('Space');
    await page.waitFor(`location.hash.includes('repos=${target.id}')`, 'one repository to apply', 3000);
    await page.settled();
    check(tag('ticking one repository after deselect all applies it alone'), (await page.eval("document.querySelector('#repo-count').textContent")) === `1 of ${meta.repos.length}`);
    await page.tabTo('#repo-search', { shift: true });
    await page.press('Escape'); // clears the search, keeps the menu open
    const cleared = await page.eval("({ value: document.querySelector('#repo-search').value, open: document.querySelector('#repo-filter').open, shown: [...document.querySelectorAll('#repo-list label.check')].filter((l) => !l.hidden).length })");
    check(tag('Escape in the search clears it and keeps the menu open'), cleared.value === '' && cleared.open && cleared.shown === meta.repos.length, JSON.stringify(cleared));
    await page.tabTo('#repo-all');
    await page.press('Space'); // partly ticked: select all
    await page.waitFor("!location.hash.includes('repos=')", 'the repository filter to reset', 3000);
    await page.settled();
    await page.press('Escape');
    const b = await page.eval("({ count: document.querySelector('#repo-count').textContent, open: document.querySelector('#repo-filter').open })");
    check(tag('all repositories restores the default; Escape closes the menu'), b.count === `All ${meta.repos.length}` && b.open === false, JSON.stringify(b));
  });

  // ---- initiatives and quality
  await step(tag('initiatives view'), async () => {
    await page.goto('/classic#/org');
    await page.focusTop();
    if (vp.mobile) {
      await page.tabTo('#nav-select');
      await page.type('Initiatives');
    } else {
      await page.tabTo('#nav-links a[data-view="initiatives"]');
      await page.press('Enter');
    }
    await page.waitFor("location.hash.startsWith('#/initiatives')", 'the initiatives view', 3000);
    await page.settled();
    const init = await getJSON('/api/initiatives');
    const s = await page.eval(`(() => {
      const table = document.querySelector('#table-init');
      const cellText = (tr, col) => { const td = tr.querySelector('[data-col="' + col + '"]'); return td ? td.textContent.trim() : null; };
      return {
        title: document.querySelector('#view-title').textContent,
        rows: [...table.querySelectorAll('tbody tr[data-row]')].map((tr) => ({
          scope: tr.dataset.row,
          median: cellText(tr, 'median_elapsed_seconds'), resolved: cellText(tr, 'resolved_mean_running_seconds'), ongoing: cellText(tr, 'ongoing_mean_running_seconds'),
          raw: cellText(tr, 'raw'), reopened: cellText(tr, 'reopened'), qa: cellText(tr, 'qa_detected'), mapping: (tr.querySelector('[data-mapping]') || { dataset: {} }).dataset.mapping || '',
        })),
        columns: [...table.querySelectorAll('thead tr:last-child th')].map((th) => th.dataset.col),
        legend: (document.querySelector('#bug-trend .legend') || {}).textContent,
        trendColumns: document.querySelectorAll('#bug-trend .chart-svg path.bar').length,
        tables: ['qa', 'analyses', 'security', 'feeds', 'scans'].map((id) => Boolean(document.querySelector('#table-' + id))),
        scanShare: [...document.querySelectorAll('#table-scans tfoot [data-col="compared"]')].map((td) => td.textContent.trim()),
        naSecurity: [...document.querySelectorAll('#table-security .na')].map((el) => el.title),
      };
    })()`);
    check(tag('initiatives view opens from the navigation by keyboard'), s.title === 'Initiatives and quality', s.title);
    const dur = /^(\d[\d,]*[dhms](?: \d+[hms])?) n = ([\d,]+)$/;
    const complete = s.rows.filter((r) => r.scope.startsWith('project:') && dur.test(r.median || '') && dur.test(r.resolved || '') && dur.test(r.ongoing || ''));
    let denominatorsMatch = false;
    if (complete.length) {
      const p = init.projects.find((x) => `project:${x.project_id}` === complete[0].scope);
      const n = (text) => Number(dur.exec(text)[2].replace(/,/g, ''));
      denominatorsMatch = Boolean(p) && n(complete[0].median) === p.summary.median_elapsed_seconds.n && n(complete[0].resolved) === p.summary.resolved_mean_running_seconds.n
        && n(complete[0].ongoing) === p.summary.ongoing_mean_running_seconds.n;
    }
    check(tag('an initiative shows elapsed (median) and running-time values with denominators'), complete.length > 0 && denominatorsMatch, JSON.stringify(s.rows.slice(0, 3)));
    check(tag('initiative table columns'), ['raw', 'eligible_resolved', 'eligible_unresolved', 'excluded', 'incomplete', 'open_at_cutoff', 'resolved_mean_running_seconds',
      'ongoing_mean_running_seconds', 'median_elapsed_seconds', 'raised', 'resolved', 'reopened', 'qa_detected'].every((c) => s.columns.includes(c)), JSON.stringify(s.columns));
    const states = { APPROVED: 'mapping approved', PROPOSED: 'mapping proposed', NONE: 'mapping none' };
    check(tag('initiative mapping state is shown'), init.projects.every((p) => (s.rows.find((r) => r.scope === `project:${p.project_id}`) || {}).mapping === states[p.config_state]), JSON.stringify(s.rows.map((r) => r.mapping)));
    check(tag('reopen and QA-detection counts carry known-field denominators'), s.rows.some((r) => /^[\d,]+ of [\d,]+$/.test(r.reopened || '') && /^[\d,]+ of [\d,]+$/.test(r.qa || '')), JSON.stringify(s.rows[0]));
    check(tag('bug trend: raised and resolved with a legend'), /Raised/.test(s.legend || '') && /Resolved/.test(s.legend || '') && s.trendColumns >= 2, `${s.legend} / ${s.trendColumns}`);
    check(tag('QA, analyses, security, feeds and scan tables'), s.tables.every(Boolean), JSON.stringify(s.tables));
    check(tag('scan coverage reads "usable comparison of qualifying PRs"'), s.scanShare.length === 1 && s.scanShare[0].startsWith(`${init.scan_total.compared} of ${init.scan_total.qual_prs}`), JSON.stringify(s.scanShare));
    if (init.security.secrets_exposed.v === null) check(tag('missing security source is N/A with its reason'), s.naSecurity.includes(init.security.secrets_exposed.na), JSON.stringify(s.naSecurity));
    await noOverflow('initiatives');
    await shot('initiatives');

    // Drill to the bug list of the first initiative.
    const first = init.projects[0];
    await page.focusTop();
    await page.tabTo(`[data-fk="bugs-project:${first.project_id}"]`);
    await page.press('Enter');
    await page.waitFor("location.hash.includes('bugs=project')", 'the bug list', 3000);
    await page.settled();
    const bugs = await page.eval("({ rows: document.querySelectorAll('#table-bugs tbody tr[data-row]').length, head: (document.querySelector('#bug-list h2') || {}).textContent })");
    check(tag('initiative row drills to its bug list'), bugs.rows > 0 && bugs.rows <= first.summary.raw && (bugs.head || '').includes(first.key), JSON.stringify(bugs));
    const sheet = await page.eval(`(() => {
      const d = document.getElementById('bug-list');
      const close = d && d.querySelector('[data-fk="bugs-close"]');
      const r = close && close.getBoundingClientRect();
      return {
        modal: Boolean(d && d.tagName === 'DIALOG' && d.open && d.matches(':modal')),
        closeInView: Boolean(r && r.top >= 0 && r.bottom <= innerHeight),
        focus: document.activeElement && document.activeElement.dataset.fk,
        stickyHead: getComputedStyle(document.querySelector('#table-bugs > thead')).position,
      };
    })()`);
    check(tag('bug list opens as a modal sheet with its Close button in view and focused'), sheet.modal && sheet.closeInView && sheet.focus === 'bugs-close' && sheet.stickyHead === 'sticky', JSON.stringify(sheet));
    await noOverflow('bug list');
    await shot('initiatives-bugs');
    // Close with the focused Close button. (Escape closes a modal dialog natively; in this harness's headless tab
    // it also marks the page hidden, which stops all later drawing, so it is checked by hand, not here.)
    await page.press('Enter');
    await page.waitFor("!location.hash.includes('bugs=')", 'the bug list to close', 3000);
    await page.settled();
    const closed = await page.eval(`({ open: Boolean(document.querySelector('dialog[open]')), focus: document.activeElement && document.activeElement.dataset.fk })`);
    check(tag('Close shuts the bug list and returns focus to its row'), !closed.open && closed.focus === `bugs-project:${first.project_id}`, JSON.stringify(closed));
  });

  // ---- sources
  await step(tag('sources view'), async () => {
    await page.goto('/classic#/org');
    await page.focusTop();
    if (vp.mobile) {
      await page.tabTo('#nav-select');
      await page.type('Sources');
    } else {
      await page.tabTo('#nav-links a[data-view="sources"]');
      await page.press('Enter');
    }
    await page.waitFor("location.hash.startsWith('#/sources')", 'the sources view', 3000);
    await page.settled();
    const cov = await getJSON('/api/coverage');
    const branches = await getJSON('/api/branches');
    const s = await page.eval(`({
      title: document.querySelector('#view-title').textContent,
      groups: document.querySelectorAll('#table-cov tbody tr[data-row]').length,
      columns: [...document.querySelectorAll('#table-cov thead th')].map((th) => th.dataset.col),
      attention: document.querySelector('#table-attention') ? document.querySelectorAll('#table-attention tbody tr[data-row]').length : 0,
      attentionEmpty: (document.querySelector('#attention .empty') || {}).textContent || '',
      branches: document.querySelectorAll('#table-branches tbody tr[data-row]').length,
      branchColumns: [...document.querySelectorAll('#table-branches thead th')].map((th) => th.dataset.col),
      csv: [...document.querySelectorAll('a.csv')].map((a) => a.getAttribute('href')),
    })`);
    check(tag('sources view opens from the navigation by keyboard'), s.title === 'Sources', s.title);
    check(tag('source coverage table'), s.groups === cov.groups.length && ['stream', 'success', 'through', 'sample', 'gaps'].every((c) => s.columns.includes(c)), JSON.stringify([s.groups, s.columns]));
    check(tag('scopes needing attention are listed'), cov.attention.length ? s.attention === cov.attention.length : /No scope needs attention/.test(s.attentionEmpty), `${s.attention} of ${cov.attention.length}`);
    check(tag('branch rules table'), s.branches === branches.length && ['default', 'contribution', 'inference', 'sample', 'distribution'].every((c) => s.branchColumns.includes(c)), JSON.stringify([s.branches, s.branchColumns]));
    check(tag('coverage CSV link'), s.csv.includes('/export.csv?view=coverage'), JSON.stringify(s.csv));
    await noOverflow('sources');
    await shot('sources');
  });

  // ---- PR contributions (people role and above)
  await step(tag('PR contributions view'), async () => {
    if (viewer) {
      await expectingRefusal('/api/prs', async () => {
        await page.goto('/classic#/prs');
      });
      const text = await page.eval("(document.querySelector('main .error') || {}).textContent || ''");
      check(tag('PR contributions are restricted for the viewer role'), /Restricted/.test(text), text);
      return;
    }
    const prs = await getJSON('/api/prs');
    await page.goto('/classic#/prs');
    const s = await page.eval(`({
      title: document.querySelector('#view-title').textContent,
      heads: [...document.querySelectorAll('#table-prs > thead th')].map((th) => (th.querySelector('.sort-label') || th).childNodes[0].textContent.trim()),
      rows: document.querySelectorAll('#table-prs > tbody > tr[data-row]').length,
      basis: document.querySelector('#pr-basis').textContent,
      basisVisible: document.querySelector('#pr-basis').getClientRects().length > 0,
      csv: [...document.querySelectorAll('a.csv')].map((a) => a.getAttribute('href')),
    })`);
    check(tag('PR table lists every contributor'), s.title === 'PR contributions' && s.rows === prs.rows.length, `${s.rows} of ${prs.rows.length}`);
    check(tag('PR table uses the two exact iteration column names'), s.heads.includes('Average review iterations') && s.heads.includes('Average maximum review iterations'), JSON.stringify(s.heads));
    check(tag('PR basis line is visible'), s.basisVisible && s.basis.includes(prs.basis), s.basis);
    check(tag('PR CSV link carries the filters'), s.csv.some((h) => h.startsWith('/export.csv?view=prs')), JSON.stringify(s.csv));
    if (prs.rows.length) {
      const first = prs.rows[0];
      await page.focusTop();
      await page.tabTo('[data-fk="sort-prs-name"]');
      await page.press('Enter');
      await page.settled();
      const names = await page.eval("[...document.querySelectorAll('#table-prs > tbody > tr[data-row] > th')].map((th) => th.textContent.trim())");
      const want = [...names].sort((x, y) => x.localeCompare(y, 'en', { numeric: true, sensitivity: 'base' }));
      check(tag('PR table sorts by employee'), JSON.stringify(names) === JSON.stringify(want) && (await page.eval("document.querySelector('#table-prs th[data-col=\"name\"]').getAttribute('aria-sort')")) === 'ascending', names.slice(0, 3).join(', '));
      await page.tabTo(`[data-fk="actor-${first.actor_key}"]`);
      await page.press('Enter');
      await page.waitFor("location.hash.includes('actor=')", 'the contributor drill-down', 3000);
      await page.settled();
      const detail = await getJSON(`/api/pr-detail?actor=${encodeURIComponent(first.actor_key)}`);
      const d = await page.eval(`({
        rows: document.querySelectorAll('#table-prdetail tbody tr[data-row]').length,
        columns: [...document.querySelectorAll('#table-prdetail thead th')].map((th) => th.dataset.col),
        links: document.querySelectorAll('#table-prdetail tbody th a[href^="http"]').length,
      })`);
      check(tag('contributor drills down to qualifying PRs with feedback evidence'), d.rows === detail.rows.length && ['evidence', 'scan', 'locstatus', 'mean', 'max'].every((c) => d.columns.includes(c))
        && d.links === detail.rows.filter((r) => /^https?:/.test(r.url || '')).length, JSON.stringify(d));
      await page.focusTop();
      await page.tabTo('#pr-search');
      const word = first.name.split(' ')[0];
      await page.type(word);
      const hits = await page.eval("[...document.querySelectorAll('#table-prs > tbody > tr[data-row]')].filter((tr) => !tr.hidden).length");
      const expected = prs.rows.filter((r) => `${r.name} ${r.title || ''}`.toLowerCase().includes(word.toLowerCase())).length;
      check(tag('PR search filters contributors'), hits === expected && expected > 0 && (await page.eval('location.hash')).includes(`q=${word}`), `${hits} of ${expected}`);
    }
    await noOverflow('PR contributions');
    await shot('prs');
  });

  // ---- outside contributors (admin only)
  await step(tag('outside contributors view'), async () => {
    const offered = await page.eval("[...document.querySelectorAll('#nav-select option')].map((o) => o.value)");
    if (meta.role !== 'admin') {
      check(tag('outside contributors entry is hidden for this role'), !offered.includes('outside'), JSON.stringify(offered));
      return;
    }
    check(tag('outside contributors entry is offered to admin'), offered.includes('outside'), JSON.stringify(offered));
    const rows = await getJSON('/api/outside');
    await page.goto('/classic#/outside');
    const s = await page.eval(`({
      title: document.querySelector('#view-title').textContent,
      rows: document.querySelectorAll('#table-outside tbody tr[data-row]').length,
      empty: (document.querySelector('main .empty') || {}).textContent || '',
    })`);
    check(tag('outside contributors view renders'), s.title === 'Outside contributors' && (rows.length ? s.rows === rows.length : /No outside/.test(s.empty)), JSON.stringify(s));
    await noOverflow('outside contributors');
    await shot('outside');
  });

  // ---- methodology page shares the look
  await step(tag('methodology page'), async () => {
    await page.cdp.send('Page.navigate', { url: `${BASE}/methodology` });
    await page.waitFor("document.readyState === 'complete' && Boolean(document.querySelector('h1'))", 'the methodology page');
    const s = await page.eval(`({
      css: Boolean(document.querySelector('link[rel="stylesheet"][href="/static/app.css"]')),
      h1: document.querySelector('h1').textContent,
      font: getComputedStyle(document.body).fontFamily,
    })`);
    check(tag('methodology page uses the shared stylesheet'), s.css && /system-ui/.test(s.font) && s.h1.length > 0, JSON.stringify(s));
    await noOverflow('methodology');
    await shot('methodology');
  });

  // ---- explanations of measures: every "?" links to an anchor that exists on the methodology page
  await step(tag('measure explanations'), async () => {
    await page.goto('/classic#/org');
    const r = await page.eval(`(async () => {
      const { HELP } = await import('/static/metrics.js');
      const html = await (await fetch('/methodology')).text();
      const anchors = Object.values(HELP).map(([, href]) => href.split('#')[1]);
      return { count: anchors.length, missing: anchors.filter((a) => !html.includes('id="' + a + '"')) };
    })()`);
    check(tag('every explanation links to an existing methodology anchor'), r.count > 20 && r.missing.length === 0, JSON.stringify(r));
    await page.focusTop();
    await page.tabTo('#summary .stat .help');
    const tip = await page.eval(`(() => {
      const t = document.getElementById('helptip');
      const a = t && t.querySelector('a.helptip-more');
      return { shown: Boolean(t && !t.hidden), text: t ? t.textContent : '', href: a ? a.getAttribute('href') : '' };
    })()`);
    check(tag('"?" shows a short explanation with a Learn more link on keyboard focus'), tip.shown && tip.text.length > 40 && /^\/methodology#m-/.test(tip.href), JSON.stringify(tip));
    await page.press('Escape');
    const hidden = await page.eval("({ hidden: document.getElementById('helptip').hidden, focus: document.activeElement && document.activeElement.className })");
    check(tag('Escape hides the explanation and keeps focus on the "?"'), hidden.hidden && hidden.focus === 'help', JSON.stringify(hidden));
  });

  // ---- long tables keep their column names in view (wide: below the sticky page header)
  if (!vp.mobile) {
    await step(tag('pinned table heads'), async () => {
      await page.goto('/classic#/initiatives');
      await page.eval(`(() => { const t = document.getElementById('table-init'); window.scrollTo(0, t.getBoundingClientRect().top + window.scrollY + Math.min(400, t.offsetHeight / 2)); return true; })()`);
      await page.waitFor("(() => { const f = document.querySelector('#table-init').closest('.table-frame').querySelector('.thead-float'); return f && !f.hidden; })()", 'the table head copy to show', 3000);
      const r = await page.eval(`(() => {
        const table = document.getElementById('table-init');
        const float = table.closest('.table-frame').querySelector('.thead-float');
        const copy = float.querySelector('thead');
        const leaf = (head) => [...head.rows[head.rows.length - 1].cells].map((c) => Math.round(c.getBoundingClientRect().width));
        return {
          copyTop: Math.round(copy.getBoundingClientRect().top),
          barBottom: Math.round(document.querySelector('.site-header').getBoundingClientRect().bottom),
          tableTop: Math.round(table.getBoundingClientRect().top),
          sticky: getComputedStyle(float).position,
          widths: JSON.stringify(leaf(copy)) === JSON.stringify(leaf(table.tHead)),
          hidden: float.getAttribute('aria-hidden'),
        };
      })()`);
      check(tag('scrolled table: a CSS-sticky copy of its head sits just below the page header, same column widths'),
        r.tableTop < r.barBottom && Math.abs(r.copyTop - r.barBottom) <= 2 && r.sticky === 'sticky' && r.widths && r.hidden === 'true', JSON.stringify(r));
      await page.eval('window.scrollTo(0, 0)');
      await page.waitFor("document.querySelector('#table-init').closest('.table-frame').querySelector('.thead-float').hidden", 'the copy to hide at the top', 3000);
      check(tag('back at the top the table shows its own head only'), true);
    });
  }

  // ---- minimal view
  await step(tag('minimal view'), async () => {
    const ready = "(() => { const m = document.getElementById('m-main'); return Boolean(m && m.getAttribute('aria-busy') === 'false' && document.querySelector('.m-figs')); })()";
    const open = async (hash) => {
      await page.cdp.send('Page.navigate', { url: `${BASE}/${hash}` });
      await page.waitFor("document.readyState === 'complete'", 'the minimal view');
      await page.waitFor(ready, 'the minimal view to render');
      await page.waitFor("Boolean(document.querySelector('.m-trend .chart-svg'))", 'the minimal chart to draw');
      await page.eval('Promise.race([new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true)))), new Promise((r) => setTimeout(() => r(false), 500))])');
    };
    // Month and year labels of the axis never overlap, whatever the period.
    const axis = `(() => {
      const labels = [...document.querySelectorAll('.m-trend .chart-svg text.tick.month, .m-trend .chart-svg text.tick.year')].map((t) => t.getBoundingClientRect());
      let overlaps = 0;
      for (let i = 0; i < labels.length; i += 1) for (let j = i + 1; j < labels.length; j += 1) {
        const a = labels[i]; const b = labels[j];
        if (a.left < b.right - 0.5 && b.left < a.right - 0.5 && a.top < b.bottom - 0.5 && b.top < a.bottom - 0.5) overlaps += 1;
      }
      const yTicks = [...document.querySelectorAll('.m-trend .chart-svg text.tick')].filter((t) => t.getAttribute('text-anchor') === 'end').map((t) => t.textContent);
      return { labels: labels.length, overlaps, yTicks, hits: document.querySelectorAll('.m-trend .chart-hit').length,
        periods: [...document.querySelectorAll('.m-seg[aria-label="Period"] button')].map((b) => b.textContent),
        metric: document.getElementById('m-metric') && document.getElementById('m-metric').value,
        options: [...document.querySelectorAll('#m-metric option')].map((o) => o.value),
        help: document.querySelectorAll('.m-fig dt .help').length + document.querySelectorAll('.m-trend-head .help').length,
        current: (document.querySelector('.view-switch a[aria-current="page"]') || {}).textContent,
        methodology: Boolean(document.querySelector('.m-top a.method-link[href="/methodology"]')) };
    })()`;
    await open('');
    const a = await page.eval(axis);
    check(tag('minimal: the five periods'), JSON.stringify(a.periods) === JSON.stringify(['All time', 'Last 5 years', 'Last 3 years', 'Last 1 year', 'Last 6 months']), JSON.stringify(a.periods));
    check(tag('minimal: measure selector, default net LOC per active person-month'), a.metric === 'net_per_pm' && ['commits', 'prs_completed', 'prs_merged', 'cycle_median_seconds'].every((k) => a.options.includes(k)), JSON.stringify(a.options));
    check(tag('minimal: numbered y-axis'), a.yTicks.length >= 2 && a.yTicks.some((t) => /\d/.test(t)), JSON.stringify(a.yTicks));
    check(tag('minimal: all time, month axis labels do not overlap'), a.labels >= 2 && a.overlaps === 0 && a.hits >= 2, JSON.stringify(a));
    check(tag('minimal: header switch, Methodology link and "?" explanations'), a.current === 'Minimal' && a.methodology && a.help === 5, JSON.stringify(a));
    // Hovering a column shows its month, year and value.
    const pt = await page.eval(`(() => { const hits = document.querySelectorAll('.m-trend .chart-hit'); const el = hits[hits.length - 2]; el.scrollIntoView({ block: 'center' }); const b = el.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
    await page.eval('Promise.race([new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true)))), new Promise((r) => setTimeout(() => r(false), 500))])');
    await page.cdp.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: pt.x, y: pt.y });
    await sleep(150);
    const tipText = await page.eval("(() => { const t = document.getElementById('tooltip'); return t && !t.hidden ? t.textContent : ''; })()");
    const shownMonth = ctx.rootScope.monthly[ctx.rootScope.monthly.length - 2].month;
    check(tag('minimal: hovering a column shows its month, year and value'), tipText.startsWith(monthLabel(shownMonth)) && /\d/.test(tipText.slice(monthLabel(shownMonth).length)), tipText);
    await page.cdp.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 1, y: 1 });
    await noOverflow('minimal');
    await shot('minimal');
    for (const [key, months] of [['5y', 60], ['3y', 36], ['1y', 12], ['6m', 6]]) {
      await open(`#period=${key}`);
      const b = await page.eval(axis);
      check(tag(`minimal: ${key} shows at most ${months} months with readable labels`), b.hits >= 1 && b.hits <= months && b.overlaps === 0, JSON.stringify({ hits: b.hits, labels: b.labels, overlaps: b.overlaps }));
    }
    await open('#metric=commits');
    const c = await page.eval("({ metric: document.getElementById('m-metric').value, unit: (document.querySelector('.m-trend .axis-title') || {}).textContent })");
    check(tag('minimal: the chosen measure is drawn and kept in the address'), c.metric === 'commits' && c.unit === 'commits', JSON.stringify(c));
    await page.eval("(() => { const s = document.getElementById('m-metric'); s.value = 'prs_completed'; s.dispatchEvent(new Event('change')); return true; })()");
    await page.waitFor("location.hash.includes('metric=prs_completed') && document.getElementById('m-metric') && document.getElementById('m-metric').value === 'prs_completed'", 'the measure to change', 5000);
    check(tag('minimal: changing the measure updates the address'), true);
  });

  // ---- error state
  await step(tag('error state'), async () => {
    await expectingRefusal('/api/scope?node=99999999', async () => {
      await page.goto('/classic#/org?node=99999999');
    });
    const text = await page.eval("(document.querySelector('main .error') || {}).textContent || ''");
    check(tag('an unknown selection shows a concise inline message'), /cannot be shown/.test(text) && /Reset filters/.test(text), text);
    await noOverflow('error state');
  });

  // ---- withheld data: months, repositories and team rows without figures
  await step(tag('withheld (restricted) data'), async () => {
    const hiddenMonth = meta.months[Math.min(2, meta.months.length - 1)];
    const shownMonth = meta.months[Math.min(5, meta.months.length - 1)];
    const withheldNum = { v: null, n: 0, na: 'restricted' };
    const withheldRepo = (r) => ({
      repo_id: r.repo_id, name: r.name, restricted: true, commits: 0, prs_merged: 0, prs_completed: 0, participations: 0, people: 0, contributors: 0,
      added: 0, removed: 0, churn_share_pct: withheldNum, loc_coverage_pct: withheldNum, quality: r.quality, default_ref: r.default_ref, contribution_ref: r.contribution_ref,
    });
    const withheldRow = (t) => ({ kind: t.kind, node: t.node, state: 'restricted' });
    const seen = { note: '', repo: null, report: null, person: null };
    await page.intercept((pathname, json) => {
      if (pathname === '/api/meta') {
        seen.note = json.membership_note || 'Totals follow organisation membership as of the pinned snapshot (synthetic note).';
        return { ...json, membership_note: seen.note };
      }
      if (pathname === '/api/tree') {
        seen.person = json[json.length - 1];
        return json.map((n) => (n.id === seen.person.id ? { ...n, net_per_pm: { v: null, n: 0, na: 'restricted: needs the people role' } } : n));
      }
      if (pathname === '/api/scope') {
        const monthly = json.monthly.map((m) => (m.month === hiddenMonth ? { month: m.month, partial: m.partial, restricted: true } : { ...m, contributors: 7 }));
        const repos = json.repos.map((r, i) => (i === 0 ? withheldRepo(r) : r));
        seen.repo = json.repos[0] || null;
        seen.report = (json.team || []).find((t) => t.kind === 'report') || null;
        const team = (json.team || []).map((t) => (t === seen.report ? withheldRow(t) : t));
        return { ...json, monthly, repos, team };
      }
      if (pathname === '/api/month') {
        const first = json.team.find((t) => t.kind === 'report');
        return { ...json, repos: json.repos.map((r, i) => (i === 0 ? withheldRepo(r) : r)), team: json.team.map((t) => (t === first ? withheldRow(t) : t)) };
      }
      return json;
    });
    try {
      await page.fresh(`/classic#/org?table=1&month=${shownMonth}`);
      const s = await page.eval(`(() => {
        const text = (el) => (el ? el.textContent.trim() : null);
        const mark = document.querySelector('.chart-svg .restricted-mark');
        const trendRow = document.querySelector('#table-trend tr[data-row="${hiddenMonth}"]');
        const repoRow = document.querySelector('#table-repos > tbody > tr[data-row="${seen.repo ? seen.repo.repo_id : 0}"]');
        const monthRepoRow = document.querySelector('#table-mrepos tbody tr[data-row]');
        const teamRow = document.querySelector('#table-team tr[data-row="report-${seen.report ? seen.report.node.id : 0}"]');
        const monthTeamRow = [...document.querySelectorAll('#table-mteam tbody tr[data-row^="report-"]')][0];
        const cells = (tr, cols) => (tr ? cols.map((c) => { const td = tr.querySelector('[data-col="' + c + '"]'); return td ? [text(td), td.dataset.v === undefined, (td.querySelector('.restricted') || {}).title || ''] : null; }) : null);
        const note = document.querySelector('#membership-note');
        return {
          mark: mark ? [text(mark), mark.getAttribute('data-month')] : null,
          bars: document.querySelectorAll('.chart-svg path.bar[data-month="${hiddenMonth}"]').length,
          otherBars: document.querySelectorAll('.chart-svg path.bar').length,
          button: (document.querySelector('button.chart-hit[data-month="${hiddenMonth}"]') || { getAttribute: () => '' }).getAttribute('aria-label'),
          trend: cells(trendRow, ['value']),
          repoName: repoRow ? text(repoRow.querySelector('th')) : null,
          repoButton: repoRow ? Boolean(repoRow.querySelector('button')) : null,
          repo: cells(repoRow, ['commits', 'prs_merged', 'participations', 'people']),
          monthRepo: cells(monthRepoRow, ['commits', 'prs_merged', 'participations']),
          monthRepoTotal: Boolean(document.querySelector('#table-mrepos tfoot')),
          team: cells(teamRow, ['value', 'month']),
          teamChip: teamRow ? text(teamRow.querySelector('.chip.state-restricted')) : null,
          monthTeam: cells(monthTeamRow, ['commits', 'revisions_per_pr', 'net']),
          tree: text(document.querySelector('[data-fk="tree-${seen.person ? seen.person.id : 0}"] .tree-net .restricted')),
          zeros: [...document.querySelectorAll('#table-trend tr[data-row="${hiddenMonth}"] td')].some((td) => td.textContent.trim() === '0'),
          noteOpen: note ? note.open : null,
          noteTitle: note ? note.querySelector('summary').title : null,
          noteShown: note ? note.querySelector('p').checkVisibility() : null,
        };
      })()`);
      const withheld = (list) => Array.isArray(list) && list.length > 0 && list.every((c) => c && c[0] === 'restricted' && c[1] && /people role/.test(c[2]));
      check(tag('withheld month: empty chart slot labelled "restricted", no zero column'), s.mark && s.mark[0] === 'restricted' && s.mark[1] === hiddenMonth && s.bars === 0 && s.otherBars >= 1
        && /restricted/.test(s.button || ''), JSON.stringify([s.mark, s.bars, s.button]));
      check(tag('withheld month: chart table says "restricted" with the role it needs'), withheld(s.trend) && !s.zeros, JSON.stringify(s.trend));
      if (seen.repo) {
        check(tag('withheld repository: name plus "restricted" instead of numbers'), s.repoName === seen.repo.name && s.repoButton === false && withheld(s.repo), JSON.stringify([s.repoName, s.repo]));
        check(tag('withheld repository in the month breakdown; no derived total'), withheld(s.monthRepo) && s.monthRepoTotal === false, JSON.stringify([s.monthRepo, s.monthRepoTotal]));
      }
      if (seen.report) {
        check(tag('withheld team row: state and "restricted" cells'), s.teamChip === 'Restricted' && withheld(s.team) && withheld(s.monthTeam), JSON.stringify([s.teamChip, s.team, s.monthTeam]));
      }
      check(tag('withheld rate in the tree reads "restricted"'), s.tree === 'restricted', String(s.tree));
      check(tag('membership note is offered on demand, not as a paragraph'), s.noteOpen === false && s.noteShown === false && s.noteTitle === seen.note, JSON.stringify([s.noteOpen, s.noteShown, s.noteTitle]));
      await page.focusTop();
      await page.tabTo('[data-fk="membership-note"]');
      await page.press('Enter');
      const opened = await page.eval("({ open: document.querySelector('#membership-note').open, text: document.querySelector('#membership-note p').textContent, shown: document.querySelector('#membership-note p').checkVisibility() })");
      check(tag('membership note opens by keyboard'), opened.open && opened.shown && opened.text === seen.note, JSON.stringify(opened));
      await noOverflow('withheld data');
      await shot('org-withheld');
    } finally {
      await page.stopIntercept();
      await page.cdp.send('Page.navigate', { url: 'about:blank' });
    }
  });

  // ---- dark colour scheme
  await step(tag('dark colour scheme'), async () => {
    const bgOf = () => page.eval("getComputedStyle(document.body).backgroundColor + ' / ' + getComputedStyle(document.body).color");
    const toggle = (expr) => page.eval(`(() => { const t = document.querySelector('.theme-toggle'); ${expr} })()`);
    // The first visit stored the (light) system preference: a later system switch must not move the page.
    await page.colorScheme('dark');
    await page.goto(`/classic#/org?month=${meta.months[Math.max(0, meta.months.length - 4)]}`);
    let bg = await bgOf();
    check(tag('system switch after first visit is ignored'), !/rgb\(13, 13, 13\)/.test(bg), bg);
    check(tag('theme switch present and off'), (await toggle("return t ? t.getAttribute('role') + ':' + t.getAttribute('aria-checked') : 'missing';")) === 'switch:false');
    await toggle('t.click();');
    bg = await bgOf();
    check(tag('dark scheme applies'), /rgb\(13, 13, 13\)/.test(bg), bg);
    check(tag('switch reports dark'), (await toggle("return t.getAttribute('aria-checked');")) === 'true');
    await page.reload();
    bg = await bgOf();
    check(tag('dark choice survives reload'), /rgb\(13, 13, 13\)/.test(bg), bg);
    await noOverflow('dark default screen');
    await shot('org-default-dark');
    await page.fold(`${vp.width}-org-default-dark-fold`);
    await page.goto('/classic#/initiatives');
    await shot('initiatives-dark');
    await page.goto('/classic#/sources');
    await shot('sources-dark');
    if (!viewer) {
      await page.goto('/classic#/prs');
      await shot('prs-dark');
    }
    // Other pages of this browser share the choice (plain navigation: the methodology page renders no view).
    await page.cdp.send('Page.navigate', { url: `${BASE}/methodology` });
    await page.waitFor("document.readyState === 'complete' && !!document.querySelector('.theme-toggle')", 'the methodology page');
    check(tag('other pages share the choice'), (await toggle("return t.getAttribute('aria-checked');")) === 'true');
    await toggle('t.click();'); // back to light for the next viewport
    const lightBg = await page.eval('getComputedStyle(document.body).backgroundColor');
    check(tag('switch back to light'), lightBg === 'rgb(246, 246, 243)', lightBg);
    await page.colorScheme('light');
  });

  await sleep(200); // let late log entries arrive
  const problems = page.problems.slice(problemsBefore).filter(unexpected);
  check(tag('no console errors or CSP violations'), problems.length === 0, problems.join(' | '));
  check(tag('no request leaves the dashboard origin'), page.external.length === externalBefore, page.external.slice(externalBefore).join(' | '));
}

// ---------------------------------------------------------------- main

async function main() {
  try {
    await access(CHROME);
  } catch {
    console.log(`SKIP: no Chrome at ${CHROME} (set CHROME_BIN to a Chrome or Chromium binary). Nothing was tested.`);
    return 0;
  }
  let meta;
  try {
    meta = await getJSON('/api/meta');
  } catch (err) {
    console.error(`FAIL: the dashboard at ${BASE} is not reachable (${err.message}). Start it or set EE_UI_BASE.`);
    return 1;
  }
  const tree = await getJSON('/api/tree');
  const rootScope = await getJSON('/api/scope');
  const people = await findPeople(meta, tree);
  await mkdir(SHOTS, { recursive: true });

  const { cdp, close } = await launchChrome();
  try {
    const page = new Page(cdp);
    await page.init();
    const widths = (process.env.EE_UI_WIDTHS || '').split(',').map(Number).filter(Boolean);
    for (const vp of VIEWPORTS) {
      if (widths.length && !widths.includes(vp.width)) continue;
      await runViewport(page, vp, { meta, tree, rootScope, people });
    }
  } catch (err) {
    if (!(err instanceof BrowserGone)) throw err;
    check('browser kept answering', false, err.message);
  } finally {
    await close();
  }

  const failed = results.filter((r) => !r.ok);
  for (const r of results) console.log(`${r.ok ? 'PASS' : 'FAIL'}  ${r.name}${r.ok ? '' : `\n        ${r.detail}`}`);
  console.log(`\n${results.length - failed.length} passed, ${failed.length} failed · role ${meta.role} · ${BASE} · screenshots in ${path.relative(process.cwd(), SHOTS) || SHOTS}`);
  return failed.length ? 1 : 0;
}

main().then((code) => {
  process.exitCode = code;
}, (err) => {
  console.error(`FAIL: ${err && err.stack ? err.stack : err}`);
  process.exitCode = 1;
});
