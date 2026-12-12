// Confirmation popups (issue #171): instead of the browser's confirm() and
// prompt(), an element with hx-confirm asks in a small popup attached to
// the button that was pressed. data-prompt="<field>" with
// data-prompt-label adds a text box, sent as that form field. Confirming
// presses the button again and lets the request through, so htmx sees an
// ordinary click (the form's submit button included).
(function () {
  'use strict';
  var open = null;    // {box, elt, button, issue}
  var pass = null;    // {elt, field, value} while a confirmed request starts
  var GAP = 10, MARGIN = 8;

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) { e.className = cls; }
    if (text) { e.textContent = text; }
    return e;
  }

  // close removes the popup; focus goes back to the button unless it moved on.
  function close(refocus) {
    var o = open;
    if (!o) { return; }
    open = null;
    o.box.remove();
    if (o.button.isConnected) {
      o.button.removeAttribute('aria-expanded');
      if (refocus) { o.button.focus(); }
    }
  }

  // key identifies an element again after a swap re-rendered it.
  function key(e) {
    return [e.tagName, e.id].concat(['action', 'hx-post', 'hx-get', 'hx-delete', 'hx-put', 'hx-vals', 'hx-confirm', 'data-prompt']
      .map(function (a) { return e.getAttribute(a) || ''; })).join('\n');
  }

  function place() {
    if (!open) { return; }
    var b = open.button.getBoundingClientRect(), box = open.box;
    var w = box.offsetWidth, h = box.offsetHeight;
    var vw = document.documentElement.clientWidth, vh = window.innerHeight;
    var mid = b.left + b.width / 2;
    var left = Math.max(MARGIN, Math.min(mid - w / 2, vw - w - MARGIN));
    var above = b.bottom + GAP + h > vh - MARGIN && b.top - GAP - h >= MARGIN;
    box.classList.toggle('above', above);
    box.style.left = left + 'px';
    box.style.top = (above ? b.top - GAP - h : b.bottom + GAP) + 'px';
    box.style.setProperty('--tip', Math.max(16, Math.min(mid - left, w - 16)) + 'px');
  }

  function proceed() {
    var o = open, input = o.box.querySelector('textarea');
    pass = { elt: o.elt, field: o.elt.getAttribute('data-prompt'), value: input ? input.value : '' };
    close(false);
    try {
      if (o.button.matches('button, a, input[type="submit"]')) { o.button.click(); } else { o.issue(true); }
    } finally { pass = null; }
  }

  function ask(elt, button, question, issue) {
    close(false);
    var label = button.textContent.replace(/\s+/g, ' ').trim().replace(/(…|\.\.\.)$/, '');
    var danger = button.classList.contains('danger');
    var box = el('div', 'confirm-pop');
    var text = el('p', '', question || elt.getAttribute('data-prompt-label'));
    var actions = el('div', 'actions');
    var yes = el('button', danger ? 'danger small' : 'small', label && label.length <= 32 ? label : 'Confirm');
    var no = el('button', 'secondary small', 'Back');
    var input = null;
    text.id = 'confirm-text';
    yes.type = no.type = 'button';
    box.setAttribute('role', 'dialog');
    box.setAttribute('aria-labelledby', text.id);
    box.setAttribute('popover', 'auto'); // closes on Escape and on a click elsewhere
    box.append(text);
    if (elt.hasAttribute('data-prompt')) {
      input = el('textarea');
      input.maxLength = 1000;
      input.rows = 3;
      input.setAttribute('aria-labelledby', text.id);
      box.append(input);
    }
    actions.append(yes, no);
    box.append(actions);
    (button.closest('dialog[open]') || document.body).append(box); // outside a modal dialog everything is inert
    open = { box: box, elt: elt, button: button, issue: issue };
    button.setAttribute('aria-expanded', 'true');
    yes.addEventListener('click', proceed);
    no.addEventListener('click', function () { close(true); });
    box.addEventListener('toggle', function (evt) {
      if (evt.newState === 'closed' && open && open.box === box) { close(box.contains(document.activeElement) || document.activeElement === document.body); }
    });
    box.showPopover();
    place();
    // A destructive action needs a deliberate press: Enter goes back.
    (input || (danger ? no : yes)).focus();
  }

  document.addEventListener('htmx:confirm', function (evt) {
    var d = evt.detail, elt = d.elt;
    if (!d.question && !elt.hasAttribute('data-prompt')) { return; }
    evt.preventDefault();
    if (pass && pass.elt === elt) { d.issueRequest(true); return; }
    var by = d.triggeringEvent && d.triggeringEvent.submitter;
    ask(elt, by || elt, d.question, d.issueRequest);
  });

  document.addEventListener('htmx:configRequest', function (evt) {
    if (pass && pass.field && pass.elt === evt.detail.elt) { evt.detail.parameters[pass.field] = pass.value; }
  });

  // A polling page part may re-render the button while the popup is open:
  // move to the new button, or close when it is gone.
  document.addEventListener('htmx:afterSettle', function () {
    if (!open) { return; }
    if (!open.box.isConnected) { open = null; return; }
    if (!open.button.isConnected) {
      var k = key(open.elt), same = null;
      document.querySelectorAll(open.elt.tagName).forEach(function (e) { if (!same && key(e) === k) { same = e; } });
      var button = same && (open.elt === open.button ? same : same.querySelector('button[type="submit"], button:not([type])'));
      if (!button) { close(false); return; }
      open.elt = same;
      open.button = button;
      button.setAttribute('aria-expanded', 'true');
    }
    place();
  });
  window.addEventListener('resize', place);
  window.addEventListener('scroll', place, true);
})();
