// Pointer spotlight on cards and the scroll-progress fallback. CSS does the animating; JS only
// writes custom properties. Reveal, theme and the hero live in hs.js and hero.js.
import { rafThrottle, rectCache, pointerProps, scrollProgress } from './lib/motion-core.js';

const root = document.documentElement;
const reduce = matchMedia('(prefers-reduced-motion: reduce)');
const fine = matchMedia('(hover: hover) and (pointer: fine)');

// Scroll progress: CSS scroll() timeline where supported, otherwise one passive rAF-throttled listener.
if (!CSS.supports('animation-timeline: scroll()')) {
  const write = rafThrottle(() => root.style.setProperty('--scroll', scrollProgress(scrollY, root.scrollHeight, innerHeight).toFixed(4)));
  addEventListener('scroll', () => write(), { passive: true });
  addEventListener('resize', () => write(), { passive: true });
  write();
}

// Spotlight: fine pointers only, re-checked live so turning on reduced motion stops it without a reload.
const live = () => fine.matches && !reduce.matches;
const caches: Array<{ invalidate(): void }> = [];
document.querySelectorAll<HTMLElement>('[data-spotlight]').forEach((el) => {
  const rect = rectCache(el); caches.push(rect);
  const write = rafThrottle((x: number, y: number) => { for (const [k, v] of Object.entries(pointerProps(rect.get(), x, y, { spotlight: true }))) el.style.setProperty(k, v); });
  el.addEventListener('pointerenter', (e) => { if (!live() || e.pointerType === 'touch') return; rect.invalidate(); el.setAttribute('data-hot', ''); }, { passive: true });
  el.addEventListener('pointermove', (e) => { if (live() && e.pointerType !== 'touch') write(e.clientX, e.clientY); }, { passive: true });
  el.addEventListener('pointerleave', () => { write.cancel(); el.removeAttribute('data-hot'); }, { passive: true });
});
if (caches.length) {
  const inval = () => caches.forEach((c) => c.invalidate());
  addEventListener('scroll', inval, { passive: true });
  addEventListener('resize', inval, { passive: true });
}
