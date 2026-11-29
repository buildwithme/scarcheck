import type { APIRoute } from 'astro';
import { site, abs } from '../../lib/site';
// SEC-008 (RFC 9116). Contact is the repository's private security advisory form. Expires is regenerated on every build (+1 year): rebuild at least yearly.
export const GET: APIRoute = () => {
  const exp = new Date(Date.now() + 365 * 864e5).toISOString().replace(/\.\d+Z$/, 'Z');
  const body = `Contact: ${site.repoUrl}/security/advisories/new\nExpires: ${exp}\nPreferred-Languages: en\nCanonical: ${abs('/.well-known/security.txt')}\n`;
  return new Response(body, { headers: { 'content-type': 'text/plain; charset=utf-8' } });
};
