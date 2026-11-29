/* Hero demo: "one mistake, last time". Four scenes, looped.
   Markup contract:
     [data-hero-demo]                      container
       .term-scene[data-scene=N]           terminal content per scene, lines are .ln
       [data-on-scene=N]                   gets .on while current scene >= N
       .scene-dots button[data-go=N]       progress + jump
       .scene-caption                      text from data-caption on the scene
       [data-hero-pause]                   pause / play (WCAG 2.2.2)
   Reduced motion: final scene shown complete, no loop, no timers. */
(function () {
  const el = document.querySelector("[data-hero-demo]");
  if (!el) return;
  el.classList.add("is-live"); // gates the hidden start states in marketing.css (R-N4)
  const scenes = Array.from(el.querySelectorAll(".term-scene"));
  const ons = Array.from(el.querySelectorAll("[data-on-scene]"));
  const dots = Array.from(el.querySelectorAll(".scene-dots button"));
  const caption = el.querySelector(".scene-caption");
  const pauseBtn = el.querySelector("[data-hero-pause]");
  const LINE_MS = 420, HOLD_MS = 2400;
  let cur = 0, timers = [], paused = false;
  const rm = matchMedia("(prefers-reduced-motion: reduce)");
  const reduce = rm.matches || new URLSearchParams(location.search).has("shot");

  const clear = () => { timers.forEach(clearTimeout); timers = []; };
  const later = (fn, ms) => timers.push(setTimeout(fn, ms));

  function paint(n, instant) {
    cur = n;
    scenes.forEach((s, i) => { s.hidden = i !== n; });
    ons.forEach((o) => {
      const at = Number(o.dataset.onScene) - 1;
      o.classList.toggle("on", n >= at);
      o.classList.toggle("settled", n > at);
    });
    dots.forEach((d, i) => { d.classList.toggle("done", i < n); d.setAttribute("aria-current", String(i === n)); });
    const s = scenes[n];
    if (caption) caption.textContent = s.dataset.caption || "";
    const title = el.querySelector(".term-bar .title");
    if (title && s.dataset.title) title.textContent = s.dataset.title;
    const lines = Array.from(s.querySelectorAll(".ln"));
    lines.forEach((l) => l.classList.toggle("on", !!instant));
    if (instant) return 0;
    let t = 120;
    lines.forEach((l) => { const d = Number(l.dataset.delay || LINE_MS); t += d; later(() => l.classList.add("on"), t); });
    return t;
  }

  function run(n) {
    clear();
    const dur = paint(n, false) + HOLD_MS;
    el.style.setProperty("--scene-ms", dur + "ms");
    // restart the dot fill animation
    const d = dots[n]; if (d) { d.setAttribute("aria-current", "false"); void d.offsetWidth; d.setAttribute("aria-current", "true"); }
    if (!paused) later(() => run((n + 1) % scenes.length), dur);
  }

  const still = () => { clear(); paint(scenes.length - 1, true); ons.forEach((o) => o.classList.add("on", "settled")); };
  if (reduce) { still(); return; }
  // The setting can change mid-visit: settle on the final scene and stop for good.
  rm.addEventListener("change", (e) => { if (e.matches) { paused = true; sync(); still(); } });

  dots.forEach((d, i) => d.addEventListener("click", () => { paused = false; sync(); run(i); }));
  function sync() {
    if (!pauseBtn) return;
    pauseBtn.setAttribute("aria-pressed", String(paused));
    pauseBtn.setAttribute("aria-label", paused ? "Play demo" : "Pause demo");
    pauseBtn.querySelector("use").setAttribute("href", paused ? "#i-play" : "#i-pause");
    el.classList.toggle("is-paused", paused);
    if (caption) caption.setAttribute("aria-live", paused ? "polite" : "off"); // announce only when the user is driving
  }
  pauseBtn && pauseBtn.addEventListener("click", () => {
    paused = !paused; sync();
    if (paused) { clear(); paint(cur, true); } else run((cur + 1) % scenes.length);
  });
  // Pause when off-screen or tab hidden: no wasted work, no surprise mid-scene.
  const io = new IntersectionObserver(([e]) => { if (!e.isIntersecting) { clear(); } else if (!paused && !timers.length) run(cur); }, { threshold: 0.2 });
  io.observe(el);
  let inView = true;
  new IntersectionObserver(([e]) => { inView = e.isIntersecting; }).observe(el);
  document.addEventListener("visibilitychange", () => { if (document.hidden) clear(); else if (!paused && inView) run(cur); });
  run(0);
})();
