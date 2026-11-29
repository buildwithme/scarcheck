/* Show the address that was asked for; the sample path stays when this file is opened directly. */
  (function () {
    var el = document.querySelector("[data-missing-path]");
    var path = location.pathname;
    if (el && location.protocol !== "file:" && !/\/404(\.html)?$/.test(path)) el.textContent = path.length > 40 ? path.slice(0, 39) + "…" : path;
  })();
