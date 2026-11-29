/* Table of contents: highlight the section being read. */
document.addEventListener("DOMContentLoaded", () => {
  const links = Array.from(document.querySelectorAll(".docs-toc a[href^='#']"));
  const heads = links.map((a) => document.getElementById(a.getAttribute("href").slice(1))).filter(Boolean);
  if (!("IntersectionObserver" in window) || !heads.length) return;
  const io = new IntersectionObserver((entries) => entries.forEach((e) => {
    if (!e.isIntersecting) return;
    links.forEach((a) => {
      const on = a.getAttribute("href") === "#" + e.target.id;
      a.classList.toggle("on", on);
      if (on) a.setAttribute("aria-current", "true"); else a.removeAttribute("aria-current");
    });
  }), { rootMargin: "-15% 0px -75% 0px" });
  heads.forEach((h) => io.observe(h));
});
