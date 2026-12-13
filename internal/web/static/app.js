// Pairtree's web UI works without this script: every link is a page.
// The script opens a turn beside the code instead, and loads diffs
// into the turn they belong to.
(function () {
  "use strict";

  function fragment(url) {
    return url + (url.indexOf("?") < 0 ? "?" : "&") + "fragment=1";
  }

  function load(url, into, then) {
    into.textContent = "Loading…";
    fetch(fragment(url), { credentials: "same-origin", redirect: "error" })
      .then(function (res) { return res.text(); })
      .then(function (html) {
        // The server escapes everything it renders; the fragment is its
        // own markup, from this origin only.
        into.innerHTML = html;
        wire(into);
        if (then) { then(); }
      })
      .catch(function () {
        into.textContent = "";
        var a = document.createElement("a");
        a.href = url;
        a.textContent = "Couldn't load it here: open the page";
        into.appendChild(a);
      });
  }

  // Diffs: loaded when their fold is first opened.
  function wire(root) {
    root.querySelectorAll("details.lazy").forEach(function (d) {
      d.addEventListener("toggle", function () {
        if (!d.open || d.dataset.loaded) { return; }
        d.dataset.loaded = "1";
        load(d.dataset.src, d.querySelector(".lazy-body"));
      });
    });
  }
  wire(document);

  // "/" puts the cursor in the search box.
  var search = document.querySelector("form[role=search] input[name=q]");
  if (search) {
    document.addEventListener("keydown", function (ev) {
      var t = ev.target;
      if (ev.key !== "/" || ev.metaKey || ev.ctrlKey || ev.altKey) { return; }
      if (t && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName))) { return; }
      ev.preventDefault();
      search.focus();
      search.select();
    });
  }

  // New history: a page made from logs that have grown since offers a
  // reload. It asks only while it is the tab in front, and stops once
  // it has offered.
  var grown = document.getElementById("grown");
  if (grown && grown.dataset.watch) {
    var timer = null;
    var asking = false;
    var check = function () {
      // One question at a time: a slow answer isn't asked for again.
      if (asking || document.visibilityState !== "visible") { return; }
      asking = true;
      fetch(grown.dataset.watch, { credentials: "same-origin", redirect: "error", cache: "no-store" })
        .then(function (res) { return res.ok ? res.text() : null; })
        .then(function (mark) {
          asking = false;
          if (mark === null || mark === grown.dataset.mark) { return; }
          grown.hidden = false;
          clearInterval(timer);
          document.removeEventListener("visibilitychange", check);
        })
        .catch(function () { asking = false; });
    };
    timer = setInterval(check, 15000);
    document.addEventListener("visibilitychange", check);
    grown.querySelector("a").addEventListener("click", function (ev) {
      ev.preventDefault();
      location.reload();
    });
  }

  // The blame gutter: a run's turn opens in the panel.
  var panel = document.getElementById("panel");
  var body = document.getElementById("panel-body");
  if (!panel || !body) { return; }
  var file = document.querySelector(".file-head .path");
  var path = file ? file.textContent : "";

  function select(key) {
    document.querySelectorAll("tbody.run").forEach(function (run) {
      run.classList.toggle("sel", key !== null && run.dataset.key === key);
    });
  }

  function open(run, link) {
    select(run.dataset.key);
    panel.hidden = false;
    load(link.getAttribute("href"), body, function () {
      // Show what the turn did to this file straight away.
      body.querySelectorAll("details.lazy").forEach(function (d) {
        if (d.dataset.path === path && !d.open) { d.open = true; }
      });
    });
  }

  document.querySelectorAll("tbody.run").forEach(function (run) {
    var link = run.querySelector("a.run-link[data-panel]");
    if (!link) { return; }
    run.classList.add("clickable");
    run.addEventListener("click", function (ev) {
      var cell = ev.target.closest("td");
      if (!cell || !cell.classList.contains("g")) { return; }
      if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.button !== 0) { return; }
      ev.preventDefault();
      open(run, link);
    });
  });

  // A link to a line (#L42) opens the turn behind that line.
  var target = /^#L\d+$/.test(location.hash) ? document.getElementById(location.hash.slice(1)) : null;
  if (target) {
    var run = target.closest("tbody.run");
    var link = run && run.querySelector("a.run-link[data-panel]");
    if (link) { open(run, link); }
  }

  document.getElementById("panel-close").addEventListener("click", function () {
    panel.hidden = true;
    body.textContent = "";
    select(null);
  });
})();
