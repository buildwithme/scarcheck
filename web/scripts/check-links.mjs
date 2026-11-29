#!/usr/bin/env node
// `npm run check:links` after a build: every internal href, src, srcset, action and CSS url() in dist/**/*.html
// must start with the base path and resolve to a file in dist. Exits 1 with the list of broken links.
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import config from '../site.config.mjs';

const walk = (d) => fs.readdirSync(d, { withFileTypes: true }).flatMap((e) => (e.isDirectory() ? walk(path.join(d, e.name)) : [path.join(d, e.name)]));
const exists = (f) => fs.existsSync(f) && fs.statSync(f).isFile();

/** @returns {string[]} "page: link" for every internal link that does not resolve to a file under dir */
export function brokenLinks(dir, base) {
  const out = [];
  for (const file of walk(dir).filter((f) => f.endsWith('.html'))) {
    const html = fs.readFileSync(file, 'utf8');
    const links = [...html.matchAll(/\b(?:href|src|action)="([^"]*)"|\bsrcset="([^"]*)"|url\(\s*['"]?([^'")]+)['"]?\s*\)/g)]
      .flatMap((m) => (m[2] != null ? m[2].split(',').map((c) => c.trim().split(/\s+/)[0]) : [m[1] ?? m[3]]));
    for (const link of links) {
      if (!link || /^(?:[a-z][a-z0-9+.-]*:|#|\/\/)/i.test(link)) continue; // external, mailto:, data:, fragment
      const clean = decodeURI(link.split(/[?#]/)[0]);
      let target;
      if (clean.startsWith('/')) {
        if (clean !== base && !clean.startsWith(base + '/')) { out.push(`${path.relative(dir, file)}: ${link} (missing base ${base})`); continue; }
        target = path.join(dir, clean.slice(base.length));
      } else target = path.resolve(path.dirname(file), clean);
      if (!(exists(target) || exists(path.join(target, 'index.html')))) out.push(`${path.relative(dir, file)}: ${link}`);
    }
  }
  return out;
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  const dir = path.resolve(process.argv[2] || 'dist');
  const bad = brokenLinks(dir, config.base);
  if (bad.length) { console.error(`${bad.length} broken internal link(s):\n${bad.map((b) => `  ${b}`).join('\n')}`); process.exit(1); }
  console.log(`Links OK: every internal link in ${path.relative(process.cwd(), dir) || '.'} resolves under ${config.base}.`);
}
