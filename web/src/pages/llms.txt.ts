import type { APIRoute } from 'astro';
import { site, abs } from '../lib/site';
import { pages } from '../lib/pages';
// DISC-009: llms.txt spec — H1, blockquote summary, H2 sections with markdown link lists.
export const GET: APIRoute = () => {
  const body = `# ${site.name}

> ${site.description}

Status: open source and early (v0.1). Free, offline CLI (Apache 2.0): ${site.repoUrl}. Pages are static HTML.

## Pages
${pages.filter((p) => !p.noindex).map((p) => `- [${p.title}](${abs(p.path)}): ${p.description}`).join('\n')}

## For agents
- [agents.md](${abs('/agents.md')}): how automated clients should use this site
- [Sitemap](${abs('/sitemap-index.xml')}): every indexable URL
- [ai.txt](${abs('/ai.txt')}): AI usage policy

## Optional
- [humans.txt](${abs('/humans.txt')}): credits
- [security.txt](${abs('/.well-known/security.txt')}): security contact
`;
  return new Response(body, { headers: { 'content-type': 'text/plain; charset=utf-8' } });
};
