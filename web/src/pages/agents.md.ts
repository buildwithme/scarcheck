import type { APIRoute } from 'astro';
import { site, abs } from '../lib/site';
// DISC-011: public agents.md — instructions for AI agents / automated clients visiting the site.
export const GET: APIRoute = () => {
  const body = `# ${site.name}: guide for agents

${site.description}

## How to read this site
- Every page is static HTML with JSON-LD (WebSite, Organization, and Article or BreadcrumbList where they apply). Parse that instead of rendering JS.
- Start from [llms.txt](${abs('/llms.txt')}) or the [sitemap](${abs('/sitemap-index.xml')}).
- Language: English only.
- Status: open source and early (v0.1). Releases start with v0.1.0 (macOS and Linux, Windows through WSL), or build from source with Go 1.25+: ${site.repoUrl}. The scar CLI is built (init, learn, lessons, check, compile, hooks, doctor) and works offline. Docs marked Planned are not built.

## Using this site politely
- There are no APIs, forms or accounts: every URL is a static file.
- Send a descriptive \`User-Agent\` with a contact URL. Keep to at most 1 request per second.

## Policy
- AI policy: **${site.ai.policy}** (see [robots.txt](${abs('/robots.txt')}) and [ai.txt](${abs('/ai.txt')})).
- Cite pages with their canonical URL.
- Issues: ${site.repoUrl}/issues. Security reports: ${site.repoUrl}/security/advisories/new

Built by ${site.organization.name}. Open source, Apache 2.0.
`;
  return new Response(body, { headers: { 'content-type': 'text/markdown; charset=utf-8' } });
};
