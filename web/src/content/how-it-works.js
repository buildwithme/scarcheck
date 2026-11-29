/* Step nav: highlight the section crossing the middle band of the viewport. */
  (function () {
    var nav = document.querySelector("[data-stepnav]");
    if (!nav || !("IntersectionObserver" in window)) return;
    var list = nav.querySelector("ol");
    var links = Array.prototype.slice.call(nav.querySelectorAll("ol a"));
    var reduce = matchMedia("(prefers-reduced-motion: reduce)");
    function setActive(id) {
      links.forEach(function (a, i) {
        if (a.hash === "#" + id) {
          a.setAttribute("aria-current", "step");
          list.style.setProperty("--p", i / (links.length - 1));
          if (list.scrollWidth > list.clientWidth) list.scrollTo({ left: a.offsetLeft - 20, behavior: reduce.matches ? "auto" : "smooth" });
        } else a.removeAttribute("aria-current");
      });
    }
    var io = new IntersectionObserver(function (entries) {
      entries.forEach(function (e) { if (e.isIntersecting) setActive(e.target.id); });
    }, { rootMargin: "-40% 0px -55% 0px" });
    links.forEach(function (a) { var s = document.getElementById(a.hash.slice(1)); if (s) io.observe(s); });
  })();
