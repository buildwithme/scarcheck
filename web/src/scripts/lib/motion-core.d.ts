export function rafThrottle<A extends unknown[]>(fn: (...a: A) => void, raf?: (cb: FrameRequestCallback) => number, caf?: (id: number) => void): ((...a: A) => void) & { cancel(): void };
export function rectCache(el: Element): { get(): DOMRect; invalidate(): void };
export function pointerProps(rect: { left: number; top: number; width: number; height: number }, x: number, y: number, o?: { tilt?: boolean; spotlight?: boolean; magnetic?: number; maxTiltDeg?: number }): Record<string, string>;
export function pauseState(apply: (el: Element, paused: boolean) => void): { setVisible(el: Element, v: boolean): void; setHidden(h: boolean): void };
export function scrollProgress(scrollY: number, scrollHeight: number, innerHeight: number): number;
