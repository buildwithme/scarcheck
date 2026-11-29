import { test } from 'node:test';
import assert from 'node:assert/strict';
import { rafThrottle, rectCache, pointerProps, pauseState, scrollProgress } from '../lib/motion-core.js';

test('rafThrottle: one write per frame, latest args win, cancel drops pending', () => {
  const q = []; const raf = (cb) => (q.push(cb), q.length); const got = [];
  const w = rafThrottle((x, y) => got.push([x, y]), raf, () => q.pop());
  w(1, 1); w(2, 2); w(3, 3);
  assert.equal(q.length, 1, 'old bug: every pointermove wrote immediately');
  q.shift()(); assert.deepEqual(got, [[3, 3]]);
  w(4, 4); w.cancel(); assert.equal(q.length, 0); assert.deepEqual(got, [[3, 3]]);
});
test('rectCache: layout read once until invalidated', () => {
  let reads = 0; const el = { getBoundingClientRect: () => (reads++, { left: 0, top: 0, width: 10, height: 10 }) };
  const c = rectCache(el); for (let i = 0; i < 50; i++) c.get();
  assert.equal(reads, 1, 'old bug: getBoundingClientRect on every pointermove');
  c.invalidate(); c.get(); assert.equal(reads, 2);
});
test('pointerProps: only transform-driving props, clamped, finite', () => {
  const r = { left: 100, top: 100, width: 200, height: 100 };
  assert.deepEqual(pointerProps(r, 200, 150, { tilt: true }), { '--ry': '0.00deg', '--rx': '0.00deg' });
  assert.deepEqual(pointerProps(r, 300, 100, { tilt: true }), { '--ry': '4.00deg', '--rx': '4.00deg' });
  assert.deepEqual(pointerProps(r, 900, -900, { tilt: true }), { '--ry': '4.00deg', '--rx': '4.00deg' }, 'clamped outside the box');
  assert.deepEqual(pointerProps(r, 150, 125, { spotlight: true }), { '--sx': '50px', '--sy': '25px' });
  assert.deepEqual(pointerProps(r, 300, 150, { magnetic: 0.5 }), { '--mx-px': '50.0px', '--my-px': '0.0px' });
  const z = pointerProps({ left: 0, top: 0, width: 0, height: 0 }, 5, 5, { tilt: true });
  assert.ok(Object.values(z).every((v) => !/NaN|Infinity/.test(v)), 'zero-size element must not emit NaN');
});
test('pauseState: tab becoming visible does not resume off-screen marquees', () => {
  const st = new Map(); const ps = pauseState((el, p) => st.set(el, p));
  ps.setVisible('a', true); ps.setVisible('b', false);
  ps.setHidden(true); assert.deepEqual([st.get('a'), st.get('b')], [true, true]);
  ps.setHidden(false);
  assert.deepEqual([st.get('a'), st.get('b')], [false, true], 'old bug: visibilitychange unpaused every marquee');
});
test('scrollProgress: bounded and safe on short pages', () => {
  assert.equal(scrollProgress(0, 500, 800), 0);
  assert.equal(scrollProgress(600, 1600, 800), 0.75);
  assert.equal(scrollProgress(-50, 1600, 800), 0);
  assert.equal(scrollProgress(5000, 1600, 800), 1, 'overscroll (iOS bounce) must not exceed 1');
});
