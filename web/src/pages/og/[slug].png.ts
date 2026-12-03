import type { APIRoute, GetStaticPaths } from 'astro';
import { host } from '../../lib/site';
import { palette } from '../../lib/color';
import { ogTitles } from '../../lib/pages';
import { png, h, logoImg } from '../../lib/render';
// DISC-006: 1200×630 OG image per page in the design's look: warm dark ground, amber mark, serif title.
export const getStaticPaths: GetStaticPaths = () => Object.keys(ogTitles).map((slug) => ({ params: { slug } }));
export const GET: APIRoute = async ({ params }) => {
  const [title, kicker] = ogTitles[params.slug!] ?? ogTitles.default;
  const node = h('div', { width: '100%', height: '100%', display: 'flex', flexDirection: 'column', justifyContent: 'space-between', padding: 72, background: palette.bgDark, color: '#f4f1ea', fontFamily: 'Serif' }, [
    h('div', { display: 'flex', alignItems: 'center', gap: 18, fontSize: 40 }, [logoImg(56), h('div', {}, 'scarcheck')]),
    h('div', { display: 'flex', flexDirection: 'column', fontSize: 96, lineHeight: 1.02, letterSpacing: -2, maxWidth: 1040 }, [
      h('div', {}, title),
      ...(kicker !== 'Scarcheck' ? [h('div', { fontStyle: 'italic', color: palette.accent }, kicker)] : []),
    ]),
    h('div', { display: 'flex', justifyContent: 'space-between', fontSize: 30, color: palette.muted }, [h('div', {}, 'Lessons, not memories, for AI coding agents.'), h('div', {}, host)]),
  ]);
  return new Response(await png(node, 1200, 630), { headers: { 'content-type': 'image/png' } });
};
