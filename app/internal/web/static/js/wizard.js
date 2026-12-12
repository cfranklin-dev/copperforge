// New-project wizard (issue #152): what the administrator types into the
// form is kept in this browser's localStorage, so leaving the page (or a
// reload) loses nothing. A fresh wizard page (data-wizard-restore) posts
// the saved values to /projects/new/form, which re-renders the form from
// them, Claude's plan included (re-parsed there, never trusted). "Clear
// form" forgets them; so does a project created by Confirm and Build.
(function () {
  'use strict';
  var KEY = 'copperforge.newProject';
  var SKIP = { csrf_token: true, confirm: true };

  function form() { return document.getElementById('wizard'); }

  function saved() {
    try {
      var v = JSON.parse(localStorage.getItem(KEY) || 'null');
      return v && typeof v === 'object' ? v : null;
    } catch (e) { return null; }
  }

  function forget() {
    try { localStorage.removeItem(KEY); } catch (e) { /* storage off */ }
  }

  function save() {
    var f = form();
    if (!f || f.hasAttribute('data-wizard-restore')) { return; }
    var data = {};
    new FormData(f).forEach(function (v, k) {
      if (!SKIP[k] && typeof v === 'string') { data[k] = v; }
    });
    try { localStorage.setItem(KEY, JSON.stringify(data)); } catch (e) { /* storage off or full */ }
  }

  // scan runs on every page load and htmx swap: a fresh wizard is filled
  // from the saved values, a re-rendered one (a plan arrived) is saved.
  function scan() {
    var f = form();
    if (!f) { return; }
    if (!f.hasAttribute('data-wizard-restore')) { save(); return; }
    f.removeAttribute('data-wizard-restore');
    var data = saved();
    if (data && Object.keys(data).length && window.htmx) {
      window.htmx.ajax('POST', '/projects/new/form', { source: f, target: '#wizard', swap: 'outerHTML', values: data });
    }
  }

  function inWizard(evt) {
    var f = form();
    return f && evt.target instanceof Node && f.contains(evt.target);
  }

  document.addEventListener('input', function (evt) { if (inWizard(evt)) { save(); } });
  document.addEventListener('change', function (evt) { if (inWizard(evt)) { save(); } });
  document.addEventListener('click', function (evt) {
    var b = evt.target instanceof Element && evt.target.closest('[data-wizard-clear]');
    if (!b) { return; }
    evt.preventDefault();
    forget();
    window.location.assign('/projects/new');
  });
  // The project was created: the next wizard starts empty.
  document.addEventListener('htmx:afterRequest', function (evt) {
    var d = evt.detail;
    if (d && d.successful && d.pathInfo && d.pathInfo.requestPath === '/projects/new/build' && d.xhr.getResponseHeader('HX-Location')) {
      forget();
    }
  });
  document.addEventListener('DOMContentLoaded', scan);
  document.addEventListener('htmx:afterSettle', scan);
})();
