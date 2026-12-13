// Following live output (issue #188): a <pre data-follow> inside a <details>
// jumps to its end when the details opens, then stays at the end as new
// lines arrive, unless the reader scrolled up; scrolling back to the end
// follows again.
(function () {
  'use strict';
  var NEAR = 24; // px from the end that still counts as "at the end"
  var watched = new WeakSet();

  function toEnd(pre) { pre.scrollTop = pre.scrollHeight; }

  function watch(pre) {
    if (watched.has(pre)) { return; }
    watched.add(pre);
    pre.cfFollow = true;
    pre.addEventListener('scroll', function () {
      pre.cfFollow = pre.scrollHeight - pre.scrollTop - pre.clientHeight <= NEAR;
    }, { passive: true });
    new MutationObserver(function () {
      if (pre.cfFollow) { toEnd(pre); }
    }).observe(pre, { childList: true, characterData: true, subtree: true });
  }

  // toggle does not bubble: listen in the capture phase.
  document.addEventListener('toggle', function (ev) {
    var d = ev.target;
    if (!(d instanceof HTMLDetailsElement) || !d.open) { return; }
    d.querySelectorAll('pre[data-follow]').forEach(function (pre) {
      watch(pre);
      pre.cfFollow = true;
      toEnd(pre);
    });
  }, true);
})();
