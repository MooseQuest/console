// Status page helpers for the auto-refresh. Optional: without this script the
// page still renders and refreshes, it just loses keyboard focus on browsers
// that cannot move DOM nodes without detaching them (WebKit).
//
// 1. Focus. A poll or Check now swaps part of the page. Chromium keeps focus on
//    a hx-preserve'd button through the swap; WebKit drops it to <body>. We note
//    the focused element's id (and caret, for text fields) before the swap and
//    put focus back after it settles, only if focus was lost and the user has
//    not moved it elsewhere. When the browser kept focus nothing is touched, so
//    no focus event fires and a screen reader says nothing.
// 2. Check now is single-flight. The button queues behind an in-flight poll
//    (hx-sync queue last) so a press is never lost; a press while a Check now is
//    already running is dropped here, so repeated Enter sends one request.
(function () {
  var saved = null;
  var checking = false;

  function isCheck(elt) {
    return !!elt && elt.hasAttribute && elt.hasAttribute("data-check-now");
  }

  document.addEventListener("htmx:beforeSwap", function (e) {
    var target = e.detail && e.detail.target;
    var a = document.activeElement;
    // Keep an earlier note when focus is already gone: a poll and a Check now
    // can swap back to back, and the second beforeSwap runs before the first
    // swap has settled and focus has been put back.
    if (!target || !a || a === document.body || !a.id || !target.contains(a)) {
      return;
    }
    saved = { id: a.id, start: null, end: null, dir: null, at: Date.now() };
    try {
      if (typeof a.selectionStart === "number") {
        saved.start = a.selectionStart;
        saved.end = a.selectionEnd;
        saved.dir = a.selectionDirection;
      }
    } catch (err) { /* buttons and some input types have no selection */ }
  });

  document.addEventListener("htmx:afterSettle", function () {
    var s = saved;
    saved = null;
    if (!s || Date.now() - s.at > 3000) {
      return;
    }
    var cur = document.activeElement;
    if (cur && cur !== document.body) {
      return; // focus survived, or the user moved it on purpose
    }
    var el = document.getElementById(s.id);
    if (!el || typeof el.focus !== "function") {
      return;
    }
    el.focus({ preventScroll: true });
    if (s.start !== null) {
      try { el.setSelectionRange(s.start, s.end, s.dir || "none"); } catch (err) { /* not a text field */ }
    }
  });

  document.addEventListener("htmx:confirm", function (e) {
    if (checking && isCheck(e.detail && e.detail.elt)) {
      e.preventDefault();
    }
  });
  document.addEventListener("htmx:beforeRequest", function (e) {
    if (isCheck(e.detail && e.detail.elt)) { checking = true; }
  });
  ["htmx:afterRequest", "htmx:sendError", "htmx:sendAbort", "htmx:timeout"].forEach(function (name) {
    document.addEventListener(name, function (e) {
      if (isCheck(e.detail && e.detail.elt)) { checking = false; }
    });
  });
})();
