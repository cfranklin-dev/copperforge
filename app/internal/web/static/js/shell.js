// Node terminals (issue #126 phase 3). A .terminal element rendered by the
// Shell tab carries the WebSocket path and the content-hashed URLs of the
// vendored xterm.js files; they are loaded only when a terminal appears.
// xterm draws with WebGL on a canvas, which works under the strict CSP.
(function () {
  'use strict';
  var loaded = {};
  function load(src, css) {
    if (!loaded[src]) {
      loaded[src] = new Promise(function (resolve, reject) {
        var el = document.createElement(css ? 'link' : 'script');
        if (css) { el.rel = 'stylesheet'; el.href = src; } else { el.src = src; }
        el.onload = resolve;
        el.onerror = function () { reject(new Error('could not load ' + src)); };
        document.head.appendChild(el);
      });
    }
    return loaded[src];
  }

  function start(box) {
    if (box.dataset.started) { return; }
    box.dataset.started = '1';
    var status = box.querySelector('.terminal-status');
    var say = function (text) { status.textContent = text; };
    load(box.dataset.css, true)
      .then(function () { return load(box.dataset.xterm); })
      .then(function () { return Promise.all([load(box.dataset.webgl), load(box.dataset.fit)]); })
      .then(function () { connect(box, say); })
      .catch(function (e) { say('The terminal could not start: ' + e.message); });
  }

  function connect(box, say) {
    var term = new Terminal({ cursorBlink: true, fontFamily: '"Source Code Pro", ui-monospace, monospace', fontSize: 14, scrollback: 5000 });
    term.open(box.querySelector('.terminal-screen'));
    try {
      term.loadAddon(new WebglAddon.WebglAddon());
    } catch (e) {
      term.dispose();
      say('This browser has no WebGL, which the terminal needs.');
      return;
    }
    var fit = new FitAddon.FitAddon();
    term.loadAddon(fit);
    fit.fit();
    var url = (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + box.dataset.ws +
      '&cols=' + term.cols + '&rows=' + term.rows;
    var ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    var ended = false;
    var opened = false;
    var end = function (text) {
      if (ended) { return; }
      ended = true;
      say(text);
      term.options.disableStdin = true;
      box.querySelector('.terminal-close').disabled = true;
    };
    ws.onopen = function () { opened = true; say('Connected as coppersmith.'); term.focus(); };
    ws.onmessage = function (e) {
      if (typeof e.data === 'string') {
        var m = JSON.parse(e.data);
        if (m.t === 'x') { end('Session ended: ' + m.reason); }
        return;
      }
      term.write(new Uint8Array(e.data));
    };
    ws.onclose = function () {
      end(opened ? 'Session ended.' : 'Could not connect. If Copperforge is behind a proxy, it must pass WebSocket upgrades on ' +
        box.dataset.ws.split('?')[0] + ' (see the deployment guide).');
    };
    var send = function (m) { if (ws.readyState === WebSocket.OPEN) { ws.send(JSON.stringify(m)); } };
    // Large pastes go in pieces the server accepts (it reads at most 64 KiB
    // of input per message).
    term.onData(function (d) {
      for (var i = 0; i < d.length; i += 8192) { send({ t: 'i', d: d.slice(i, i + 8192) }); }
    });
    term.onResize(function (s) { send({ t: 'r', c: s.cols, r: s.rows }); });
    var refit = function () { if (!ended) { fit.fit(); } };
    window.addEventListener('resize', refit);
    box.querySelector('.terminal-close').addEventListener('click', function () { ws.close(); });
    // hx-boost swaps the page without unloading it: close the shell when
    // the terminal leaves the document.
    var watch = new MutationObserver(function () {
      if (!document.contains(box)) {
        watch.disconnect();
        window.removeEventListener('resize', refit);
        ws.close();
        term.dispose();
      }
    });
    watch.observe(document.body, { childList: true, subtree: true });
  }

  function scan() { document.querySelectorAll('.terminal[data-ws]').forEach(start); }
  document.addEventListener('DOMContentLoaded', scan);
  document.addEventListener('htmx:afterSettle', scan);
})();
