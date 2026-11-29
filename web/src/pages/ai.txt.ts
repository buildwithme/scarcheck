import type { APIRoute } from 'astro';
import { site } from '../lib/site';
// DISC-010: ai.txt (Spawning-style) mirrors robots.txt AI policy.
export const GET: APIRoute = () => {
  const allow = site.ai.policy === 'allow';
  const body = `# ai.txt for ${site.name}. Policy: ${site.ai.policy}
# Contact: ${site.repoUrl}/issues
User-Agent: *
${allow ? 'Allow: /' : 'Disallow: /'}
${allow ? '' : 'Disallow: *.jpg\nDisallow: *.png\nDisallow: *.webp\n'}`;
  return new Response(body, { headers: { 'content-type': 'text/plain; charset=utf-8' } });
};
