import type { APIRoute } from 'astro';
import { logoSvg } from '../lib/render';
export const GET: APIRoute = () => new Response(logoSvg(), { headers: { 'content-type': 'image/svg+xml' } });
