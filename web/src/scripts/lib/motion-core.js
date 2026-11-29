// Pure, DOM-light helpers for the motion runtime. Plain JS so node:test can import them directly
// (src/scripts/test/motion-core.test.mjs).

/** Coalesce calls to one per animation frame; the latest arguments win. Writes happen only inside rAF. */
export function rafThrottle(fn, raf = globalThis.requestAnimationFrame, caf = globalThis.cancelAnimationFrame) {
  let id = 0, args = null;
  const run = () => { id = 0; const a = args; args = null; fn(...a); };
  const schedule = (...a) => { args = a; if (!id) id = raf(run); };
  schedule.cancel = () => { if (id && caf) caf(id); id = 0; args = null; };
  return schedule;
}

/** Layout read cache: getBoundingClientRect() at most once until invalidated (scroll/resize/enter). */
export function rectCache(el) {
  let r = null;
  return { get: () => (r ??= el.getBoundingClientRect()), invalidate: () => { r = null; } };
}

const clamp01 = (v) => (v < 0 ? 0 : v > 1 ? 1 : Number.isFinite(v) ? v : 0.5);

/** Pointer position → custom-property values. Pure; no DOM access. */
export function pointerProps(rect, clientX, clientY, { tilt = false, spotlight = false, magnetic = 0, maxTiltDeg = 8 } = {}) {
  const w = rect.width || 1, h = rect.height || 1;
  const lx = clientX - rect.left, ly = clientY - rect.top;
  const x = clamp01(lx / w), y = clamp01(ly / h);
  const out = {};
  if (spotlight) { out['--sx'] = `${Math.round(lx)}px`; out['--sy'] = `${Math.round(ly)}px`; }
  if (tilt) { out['--ry'] = `${((x - 0.5) * maxTiltDeg).toFixed(2)}deg`; out['--rx'] = `${((0.5 - y) * maxTiltDeg).toFixed(2)}deg`; }
  if (magnetic) { const s = Math.min(1, Math.max(0, magnetic)); out['--mx-px'] = `${((lx - w / 2) * s).toFixed(1)}px`; out['--my-px'] = `${((ly - h / 2) * s).toFixed(1)}px`; }
  return out;
}

/** Marquee pause state: paused when the tab is hidden OR the element is off-screen. */
export function pauseState(apply) {
  const visible = new Map();
  let hidden = false;
  const sync = (el) => apply(el, hidden || !visible.get(el));
  return {
    setVisible(el, v) { visible.set(el, !!v); sync(el); },
    setHidden(h) { hidden = !!h; for (const el of visible.keys()) sync(el); },
  };
}

/** Scroll progress 0..1, safe for non-scrollable pages. */
export const scrollProgress = (scrollY, scrollHeight, innerHeight) => {
  const h = scrollHeight - innerHeight;
  return h > 0 ? Math.min(1, Math.max(0, scrollY / h)) : 0;
};
