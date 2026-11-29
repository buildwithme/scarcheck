/* Docs search on top of hs.js [data-filter]: hide empty groups, count results,
     suggestion chips, clear, Enter opens the first hit, ?q= prefill (from 404). */
  document.addEventListener("DOMContentLoaded", function () {
    var form = document.querySelector("[data-doc-search]");
    var input = document.getElementById("doc-q");
    var count = document.getElementById("doc-count");
    var groups = Array.prototype.slice.call(document.querySelectorAll("[data-grp]"));
    var hideOnSearch = document.querySelectorAll("[data-hide-on-search]");
    function update() {
      var q = input.value.trim();
      var total = 0;
      groups.forEach(function (g) {
        var shown = g.querySelectorAll("[data-row]:not([hidden])").length;
        g.hidden = shown === 0;
        total += shown;
      });
      form.classList.toggle("has-q", q.length > 0);
      Array.prototype.forEach.call(hideOnSearch, function (el) { el.hidden = q.length > 0; });
      count.textContent = q ? (total === 1 ? "1 page section matches" : total + " page sections match") + " “" + q + "”" : "";
    }
    function setQuery(q) { input.value = q; input.dispatchEvent(new Event("input", { bubbles: true })); }
    input.addEventListener("input", update); /* runs after hs.js's own filter listener */
    Array.prototype.forEach.call(document.querySelectorAll("[data-q]"), function (b) {
      b.addEventListener("click", function () { setQuery(b.dataset.q); input.focus(); });
    });
    Array.prototype.forEach.call(document.querySelectorAll("[data-clear]"), function (b) {
      b.addEventListener("click", function () { setQuery(""); input.focus(); });
    });
    form.addEventListener("submit", function (e) {
      e.preventDefault();
      var first = document.querySelector("#doc-index [data-row]:not([hidden]) a");
      if (input.value.trim() && first) location.href = first.href;
    });
    var q = new URLSearchParams(location.search).get("q");
    if (q) setQuery(q);
  });
