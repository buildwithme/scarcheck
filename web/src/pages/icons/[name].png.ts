import type { APIRoute, GetStaticPaths } from 'astro';
import { palette } from '../../lib/color';
import { png, h, logoImg } from '../../lib/render';
// PERF-016 / RSP-012: PWA and touch icons from the Scarcheck mark. Maskable keeps the mark in the safe zone.
const sizes: Record<string, { s: number; pad: number; rx: number }> = {
  'icon-192': { s: 192, pad: 0, rx: 8 }, 'icon-512': { s: 512, pad: 0, rx: 8 },
  'maskable-512': { s: 512, pad: 0.16, rx: 0 }, 'apple-touch-icon': { s: 180, pad: 0, rx: 0 },
};
export const getStaticPaths: GetStaticPaths = () => Object.keys(sizes).map((name) => ({ params: { name } }));
export const GET: APIRoute = async ({ params }) => {
  const { s, pad, rx } = sizes[params.name!];
  const node = h('div', { width: '100%', height: '100%', display: 'flex', alignItems: 'center', justifyContent: 'center', background: rx ? 'transparent' : palette.accent }, [logoImg(Math.round(s * (1 - pad * 2)), rx)]);
  return new Response(await png(node, s, s), { headers: { 'content-type': 'image/png' } });
};
