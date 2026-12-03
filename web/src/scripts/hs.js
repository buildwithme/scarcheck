/* Scarcheck mockup behaviour. No framework, no build step.
   Wires: theme, scroll reveal, nav, mobile menu, tabs, segmented controls,
   copy buttons, form validation, docs filter.
   All hooks are data-attributes so pages stay plain HTML. */
(function () {
  const root = document.documentElement;
  root.classList.add("js");
  const reduce = matchMedia("(prefers-reduced-motion: reduce)");

  /* Theme, ?theme= and ?shot= are applied before paint by the inline script in Base.astro. */
  const params = new URLSearchParams(location.search);

  const $ = (s, c = document) => c.querySelector(s);
  const $$ = (s, c = document) => Array.from(c.querySelectorAll(s));

  function ready(fn) { document.readyState !== "loading" ? fn() : document.addEventListener("DOMContentLoaded", fn); }

  ready(() => {
    /* Theme toggle buttons: [data-theme-toggle] */
    $$("[data-theme-toggle]").forEach((b) => {
      const sync = () => b.setAttribute("aria-label", root.dataset.theme === "dark" ? "Switch to light theme" : "Switch to dark theme");
      sync();
      b.addEventListener("click", () => {
        const apply = () => {
          root.dataset.theme = root.dataset.theme === "dark" ? "light" : "dark";
          try { localStorage.setItem("hs-theme", root.dataset.theme); } catch (e) { /* private mode */ }
          $$("[data-theme-toggle]").forEach((t) => t.setAttribute("aria-label", root.dataset.theme === "dark" ? "Switch to light theme" : "Switch to dark theme"));
        };
        document.startViewTransition && !reduce.matches ? document.startViewTransition(apply) : apply();
      });
    });

    /* Scroll reveal */
    root.classList.add("reveal-ready"); // turns off the 3 s fail-safe in motion.css
    const revs = $$(".reveal, .reveal-scale");
    /* screenshot mode, or hs.js arrived after the 3 s fail-safe already showed everything: keep it shown (no re-hide) */
    if (params.has("shot") || performance.now() > 2900) revs.forEach((r) => r.classList.add("is-in"));
    else if ("IntersectionObserver" in window && revs.length) {
      const io = new IntersectionObserver((es) => es.forEach((e) => { if (e.isIntersecting) { e.target.classList.add("is-in"); io.unobserve(e.target); } }), { threshold: 0.15, rootMargin: "0px 0px -40px 0px" });
      revs.forEach((r) => io.observe(r));
    } else revs.forEach((r) => r.classList.add("is-in"));

    /* Pause the hero glow loop while the hero is off-screen (DSN-010) */
    const hero = $(".hero");
    if (hero && "IntersectionObserver" in window) new IntersectionObserver(([e]) => hero.classList.toggle("is-off", !e.isIntersecting)).observe(hero);

    /* Marketing nav: solid after scroll */
    const nav = $(".site-nav");
    if (nav) {
      const on = () => nav.classList.toggle("is-scrolled", scrollY > 8);
      on(); addEventListener("scroll", on, { passive: true });
    }

    /* Mobile nav: [data-toggle="#mnav"] toggles hidden + aria-expanded. Escape, or focus leaving it, closes it
       (it covers the page, so focus must never sit behind it: WCAG 2.4.11). */
    $$("[data-toggle]").forEach((t) => {
      const target = $(t.dataset.toggle);
      if (!target) return;
      const set = (open, focusBack) => {
        target.hidden = !open;
        t.setAttribute("aria-expanded", String(open));
        document.body.classList.toggle("nav-open", open);
        if (open) { const f = target.querySelector("a, button"); f && f.focus({ preventScroll: true }); }
        else if (focusBack) t.focus();
      };
      t.setAttribute("aria-expanded", String(!target.hidden));
      t.addEventListener("click", () => set(target.hidden));
      document.addEventListener("keydown", (e) => { if (e.key === "Escape" && !target.hidden) set(false, true); });
      document.addEventListener("focusin", (e) => { if (!target.hidden && !target.contains(e.target) && e.target !== t) set(false); });
    });

    /* Tabs: [role=tablist] > [role=tab][aria-controls] */
    $$("[role='tablist']").forEach((list) => {
      const tabs = $$("[role='tab']", list);
      const select = (t, focus) => {
        tabs.forEach((x) => { const on = x === t; x.setAttribute("aria-selected", String(on)); x.tabIndex = on ? 0 : -1; const p = document.getElementById(x.getAttribute("aria-controls")); if (p) p.hidden = !on; });
        if (focus) t.focus();
      };
      const fromHash = tabs.find((t) => location.hash && (t.getAttribute("aria-controls") === location.hash.slice(1) || t.id === location.hash.slice(1)));
      if (fromHash) select(fromHash);
      tabs.forEach((t, i) => {
        t.addEventListener("click", () => select(t));
        t.addEventListener("keydown", (e) => {
          if (e.key === "ArrowRight") select(tabs[(i + 1) % tabs.length], true);
          if (e.key === "ArrowLeft") select(tabs[(i - 1 + tabs.length) % tabs.length], true);
        });
      });
    });

    /* Segmented / pressed groups: [data-pressed-group] */
    $$("[data-pressed-group]").forEach((g) => $$("button", g).forEach((b) => b.addEventListener("click", () => {
      $$("button", g).forEach((x) => x.setAttribute("aria-pressed", String(x === b)));
      g.dispatchEvent(new CustomEvent("hs:change", { detail: b.dataset.value, bubbles: true }));
    })));
    /* Toggle tags: button.tag[aria-pressed] */
    $$("button.tag[aria-pressed]").filter((b) => !b.closest("[data-pressed-group]")).forEach((b) => b.addEventListener("click", () => b.setAttribute("aria-pressed", String(b.getAttribute("aria-pressed") !== "true"))));


    /* Toast region (sw-register.ts puts its "New version" toast here) */
    if (!$(".toasts")) { const w = document.body.appendChild(document.createElement("div")); w.className = "toasts"; w.setAttribute("role", "status"); w.setAttribute("aria-live", "polite"); }

    if (!$("#hs-live")) { const l = document.body.appendChild(document.createElement("div")); l.className = "sr-only"; l.id = "hs-live"; l.setAttribute("role", "status"); }

    /* Copy buttons: [data-copy="text"]. "Copied" only when it really was; otherwise select the text and say how. */
    $$("[data-copy]").forEach((b) => b.addEventListener("click", async () => {
      let ok = true;
      try { await navigator.clipboard.writeText(b.dataset.copy); } catch (_) { ok = false; }
      const label = b.querySelector("span"), use = b.querySelector("use");
      const prev = label ? label.textContent : "", prevAria = b.getAttribute("aria-label"), prevIcon = use && use.getAttribute("href");
      const msg = ok ? "Copied" : /Mac|iP/.test(navigator.platform) ? "Press ⌘C" : "Press Ctrl+C";
      if (!ok) { const pre = b.parentElement.querySelector("pre, code, .cmd-line > span:not(.prompt)"); if (pre) getSelection().selectAllChildren(pre); }
      b.classList.toggle("is-copied", ok); if (label) label.textContent = msg;
      if (prevAria) b.setAttribute("aria-label", msg);
      const live = $("#hs-live"); live.textContent = msg; // hidden status region, not the visible .toasts stack (R-S7)
      if (use && ok) use.setAttribute("href", "#i-check");
      setTimeout(() => { b.classList.remove("is-copied"); if (label) label.textContent = prev; if (prevAria) b.setAttribute("aria-label", prevAria); if (use) use.setAttribute("href", prevIcon); live.textContent = ""; }, 1600);
    }));

    /* Form validation: required + type=email, shows .error-text from data-error */
    function validate(form) {
      let ok = true; let first = null;
      $$("[required]", form).forEach((inp) => {
        const field = inp.closest(".field");
        const bad = !inp.value.trim() || (inp.type === "email" && !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(inp.value));
        inp.setAttribute("aria-invalid", String(bad));
        let msg = field && field.querySelector(".error-text");
        if (bad && field && !msg) {
          msg = document.createElement("p"); msg.className = "error-text"; msg.id = (inp.id || "f") + "-err";
          msg.innerHTML = '<svg class="i i-sm" aria-hidden="true"><use href="#i-alert-circle"/></svg><span></span>';
          msg.querySelector("span").textContent = inp.dataset.error || "This field is required.";
          field.appendChild(msg);
        }
        // Keep the hint (data-hint remembers the original describedby) and add or drop the error id.
        if (!("hint" in inp.dataset)) inp.dataset.hint = inp.getAttribute("aria-describedby") || "";
        if (!bad && msg) msg.remove();
        inp.setAttribute("aria-describedby", [inp.dataset.hint, bad && msg ? msg.id : ""].filter(Boolean).join(" "));
        if (!inp.getAttribute("aria-describedby")) inp.removeAttribute("aria-describedby");
        if (bad) { ok = false; first = first || inp; }
      });
      if (!ok) { first.focus(); if (!reduce.matches) { form.classList.remove("shake"); void form.offsetWidth; form.classList.add("shake"); } }
      return ok;
    }
    // novalidate only once JS runs: without JS the browser's own validation still guards the plain form post.
    $$("form[data-validate]").forEach((f) => { f.noValidate = true; f.addEventListener("submit", (e) => { if (!validate(f)) e.preventDefault(); }); });

    /* Live filter: input[data-filter="#list"] hides children whose text does not match */
    $$("[data-filter]").forEach((inp) => {
      const list = $(inp.dataset.filter); if (!list) return;
      const empty = inp.dataset.empty ? $(inp.dataset.empty) : null;
      inp.addEventListener("input", () => {
        const q = inp.value.trim().toLowerCase(); let shown = 0;
        $$("[data-row]", list).forEach((r) => { const hit = !q || r.textContent.toLowerCase().includes(q); r.hidden = !hit; if (hit) shown++; });
        if (empty) empty.hidden = shown > 0;
      });
    });

    /* "/" focuses search, like most dev tools */
    document.addEventListener("keydown", (e) => {
      if (e.key === "/" && !/input|textarea|select/i.test(document.activeElement.tagName)) {
        const s = $("[data-search]"); if (s) { e.preventDefault(); s.focus(); }
      }
    });

  });
})();
