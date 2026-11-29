import type { APIRoute } from 'astro';
import { site, abs } from '../lib/site';
// DISC-001 / DISC-019: explicit, documented AI-crawler policy from site.config.mjs → ai.policy.
const AI_TRAINING = ['GPTBot', 'ClaudeBot', 'Google-Extended', 'CCBot', 'Applebot-Extended', 'Meta-ExternalAgent', 'Bytespider'];
const AI_SEARCH = ['OAI-SearchBot', 'ChatGPT-User', 'PerplexityBot', 'Claude-User', 'Claude-SearchBot'];
export const GET: APIRoute = () => {
  const p = site.ai.policy;
  const training = p === 'allow' ? 'Allow: /' : 'Disallow: /';
  const search = p === 'disallow' ? 'Disallow: /' : 'Allow: /';
  const body = [
    `# robots.txt for ${site.name}. AI policy: ${p}. See /ai.txt and /llms.txt.`,
    'User-agent: *', 'Allow: /', '',
    '# AI search / answer engines (cite + link back)', ...AI_SEARCH.map((b) => `User-agent: ${b}`), search, '',
    '# AI training crawlers', ...AI_TRAINING.map((b) => `User-agent: ${b}`), training, '',
    `Sitemap: ${abs('/sitemap-index.xml')}`, '',
  ].join('\n');
  return new Response(body, { headers: { 'content-type': 'text/plain; charset=utf-8' } });
};
