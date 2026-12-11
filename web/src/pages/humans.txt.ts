import type { APIRoute } from 'astro';
import { site } from '../lib/site';
// DSN-017: public credits (site.author, one config value) and the source.
const team = site.author ? `Creator: ${site.author.name}\nSite: ${site.author.url}\n` : '';
export const GET: APIRoute = () => new Response(`/* TEAM */\n${team}Built by: ${site.organization.name}\nSource: ${site.repoUrl}\nLicense: Apache-2.0\n\n/* SITE */\nStandards: Web Standards Lab v1\nProduct: Scarcheck, lessons for AI coding agents\nStack: Astro, Cloudflare Pages, Geist, Instrument Serif\n`, { headers: { 'content-type': 'text/plain; charset=utf-8' } });
