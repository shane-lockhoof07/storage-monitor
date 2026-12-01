// Auto-refresh for the dashboard.
//
// A full page reload is deliberate: the page is ~15KB of server-rendered HTML
// and re-rendering it in JS would duplicate every severity rule already in
// view.go. Cheaper to maintain, and there is exactly one source of truth.
(function () {
  "use strict";

  // The collector writes every 5 minutes, so polling faster only wastes
  // requests. 60s keeps a left-open tab reasonably current without hammering
  // a small host that is busy running other things.
  var INTERVAL_MS = 60000;

  var timer = null;

  function reload() {
    window.location.reload();
  }

  function start() {
    if (timer === null) {
      timer = window.setInterval(reload, INTERVAL_MS);
    }
  }

  function stop() {
    if (timer !== null) {
      window.clearInterval(timer);
      timer = null;
    }
  }

  // Don't refresh a tab nobody is looking at -- it would keep the server busy
  // serving requests into the void. Refresh once on return so the data the
  // user sees on focus is current.
  document.addEventListener("visibilitychange", function () {
    if (document.hidden) {
      stop();
    } else {
      reload();
    }
  });

  var btn = document.getElementById("refresh");
  if (btn) {
    btn.addEventListener("click", function () {
      btn.disabled = true;
      btn.textContent = "Refreshing…";
      reload();
    });
  }

  if (!document.hidden) {
    start();
  }
})();
