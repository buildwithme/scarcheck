// Build-time PNG rendering (satori → SVG → resvg → PNG). Never runs at request time.
import satori from 'satori';
import { Resvg } from '@resvg/resvg-js';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
const require = createRequire(import.meta.url);
// Satori needs woff/ttf, not woff2: the design's display serif, Instrument Serif.
const file = (s: string) => readFileSync(require.resolve(`@fontsource/instrument-serif/files/instrument-serif-latin-400-${s}.woff`));
const fonts = [
  { name: 'Serif', data: file('normal'), weight: 400 as const, style: 'normal' as const },
  { name: 'Serif', data: file('italic'), weight: 400 as const, style: 'italic' as const },
];
export async function png(node: any, width: number, height: number) {
  const svg = await satori(node, { width, height, fonts });
  return new Resvg(svg, { fitTo: { mode: 'width', value: width } }).render().asPng();
}
export const h = (type: string, style: Record<string, unknown>, children?: unknown, props: Record<string, unknown> = {}) => ({ type, props: { style, children, ...props } });
/** The Scarcheck mark (design/assets/img/logo.svg) as SVG markup; `rx` 8 of 32 by default. */
export const logoSvg = (rx = 8) => `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="${rx}" fill="#FFB224"/><g fill="none" stroke="#13120F" stroke-width="2.6" stroke-linecap="round" stroke-linejoin="round"><path d="M17.56 7.14A9 9 0 1 0 24.46 19.08"/><path d="M21.56 20.43 24.46 19.08 25.81 21.98"/><path d="M11.8 16.2 14.7 19.1 20.4 12.8"/></g></svg>`;
export const logoImg = (size: number, rx = 8) => h('img', { width: size, height: size }, undefined, { src: `data:image/svg+xml;base64,${Buffer.from(logoSvg(rx)).toString('base64')}`, width: size, height: size });
