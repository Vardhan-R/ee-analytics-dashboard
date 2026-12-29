// Light / dark theme. Loaded as a classic (blocking) script at the top of <head> so the page is painted in the
// right theme from the first frame.
//
// - First visit on this browser: the operating system's preference is read ONCE and remembered, so later changes
//   of the system setting no longer move the page.
// - The choice lives in localStorage: per browser profile on this machine, never synchronised across machines,
//   kept across reloads and shared by the tabs of this browser (an open tab follows a change made in another).
// - The switch is added to the element marked data-theme-slot (or the page header) with DOM APIs only.
(function () {
  'use strict';
  var KEY = 'ee-theme';
  var root = document.documentElement;

  function valid(v) {
    return v === 'light' || v === 'dark';
  }
  function load() {
    try {
      var v = window.localStorage.getItem(KEY);
      return valid(v) ? v : null;
    } catch (e) {
      return null; // storage disabled: follow the system for this page view only
    }
  }
  function save(v) {
    try {
      window.localStorage.setItem(KEY, v);
    } catch (e) {
      /* not persisted; the page still switches */
    }
  }
  function system() {
    return window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
  }

  var theme = load();
  if (!theme) {
    theme = system();
    save(theme); // remember the first-visit default: the system setting is not followed afterwards
  }
  root.setAttribute('data-theme', theme);

  var switches = [];
  function apply(next, persist) {
    theme = next;
    root.setAttribute('data-theme', next);
    if (persist) save(next);
    for (var i = 0; i < switches.length; i++) {
      var dark = next === 'dark';
      switches[i].setAttribute('aria-checked', dark ? 'true' : 'false');
      switches[i].title = dark ? 'Dark mode (click for light)' : 'Light mode (click for dark)';
      switches[i].firstChild.firstChild.textContent = dark ? '☾' : '☀'; // moon / sun inside the knob
    }
  }

  function build() {
    var btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'theme-toggle';
    btn.setAttribute('role', 'switch');
    btn.setAttribute('aria-label', 'Dark mode');
    var track = document.createElement('span');
    track.className = 'theme-toggle-track';
    track.setAttribute('aria-hidden', 'true');
    var knob = document.createElement('span');
    knob.className = 'theme-toggle-knob'; // carries the sun (left, light) or the moon (right, dark)
    track.appendChild(knob);
    btn.appendChild(track);
    btn.addEventListener('click', function () {
      apply(theme === 'dark' ? 'light' : 'dark', true);
    });
    return btn;
  }

  function mount() {
    var slots = document.querySelectorAll('[data-theme-slot]');
    if (!slots.length) {
      var header = document.querySelector('header');
      if (header) slots = [header];
    }
    for (var i = 0; i < slots.length; i++) {
      var btn = build();
      switches.push(btn);
      slots[i].appendChild(btn);
    }
    apply(theme, false);
  }

  // Another tab of this browser changed the theme: follow it.
  window.addEventListener('storage', function (e) {
    if (e.key === KEY && valid(e.newValue) && e.newValue !== theme) apply(e.newValue, false);
  });

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', mount);
  } else {
    mount();
  }
})();
