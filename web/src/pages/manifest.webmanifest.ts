import type { APIRoute } from 'astro';
import { site, url } from '../lib/site';
import { palette } from '../lib/color';
// PERF-016: complete manifest (192/512/maskable icons, standalone).
export const GET: APIRoute = () => new Response(JSON.stringify({
  id: url('/'), name: site.name, short_name: site.shortName, description: site.description, lang: site.locales.default,
  start_url: url('/?source=pwa'), scope: url('/'), display: 'standalone',
  theme_color: palette.accent, background_color: palette.bg,
  icons: [
    { src: url('/icons/icon-192.png'), sizes: '192x192', type: 'image/png' },
    { src: url('/icons/icon-512.png'), sizes: '512x512', type: 'image/png' },
    { src: url('/icons/maskable-512.png'), sizes: '512x512', type: 'image/png', purpose: 'maskable' },
  ],
}, null, 2), { headers: { 'content-type': 'application/manifest+json' } });
