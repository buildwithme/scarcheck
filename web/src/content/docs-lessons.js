/* Docs menu: always open on wide screens, collapsed on phones. */
  (function () {
    var menu = document.querySelector("[data-docs-menu]");
    if (!menu) return;
    var wide = matchMedia("(min-width: 801px)");
    var sync = function () { menu.open = wide.matches; };
    sync();
    wide.addEventListener("change", sync);
    menu.addEventListener("toggle", function () { if (wide.matches && !menu.open) menu.open = true; });
  })();
  /* "On this page": highlight the section crossing the upper third of the viewport. */
  (function () {
    var toc = document.querySelector("[data-toc]");
    if (!toc || !("IntersectionObserver" in window)) return;
    var links = Array.prototype.slice.call(toc.querySelectorAll("a"));
    var io = new IntersectionObserver(function (entries) {
      entries.forEach(function (e) {
        if (!e.isIntersecting) return;
        links.forEach(function (a) {
          var on = a.hash === "#" + e.target.id;
          a.classList.toggle("on", on);
          if (on) a.setAttribute("aria-current", "location"); else a.removeAttribute("aria-current");
        });
      });
    }, { rootMargin: "-20% 0px -70% 0px" });
    links.forEach(function (a) { var s = document.getElementById(a.hash.slice(1)); if (s) io.observe(s); });
  })();
