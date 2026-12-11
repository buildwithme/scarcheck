# Scarcheck website

Public marketing site and docs for Scarcheck (lessons for AI coding agents). Plain static files built with Astro from the approved design in [`../design/`](../design/README.md), hosted on Cloudflare Pages (company account, project `scarcheck`) at https://scarcheck.tech/. No analytics, no forms, no accounts, no server code.

The public credit is one value, `author` in `site.config.mjs` (DSN-017); it feeds the footer, humans.txt, JSON-LD and the author meta. Set it to `null` to drop it everywhere. Every GitHub link derives from `repoUrl` in the same file.

## Run it
```bash
npm ci
npm run dev           # http://localhost:4321/
npm run build         # static site in dist/
npm run preview       # serve dist/ at http://localhost:4321/
npm test              # node:test: kit-seo, motion core, the link checker
npm run check:links   # after a build: every internal link in dist/ resolves under the base path
```

Screenshots: add `?shot=1` (final states, no animation) and `?theme=dark|light`.

## Deploy
Run `npm test`, `npm run build` and `npm run check:links` here first, then publish `dist/` from this Mac to the company Cloudflare account: `npx wrangler pages deploy dist --project-name scarcheck --branch main`. A production release follows the release check in the company rules. Every `*.pages.dev` address of the project is behind Google sign-in (Cloudflare Access); only scarcheck.tech and www.scarcheck.tech are public.

`site` and `base` in `site.config.mjs` (and `astro.config.mjs`, which reads them) must match the site URL. Content HTML uses root-relative links like `/docs/`; `fill()` in `src/lib/site.ts` puts the base in front, and Astro code uses `url()` from the same file.

## Where things are
```
site.config.mjs          identity, site URL and base path, author credit, repoUrl
src/lib/pages.ts         every page: path, content file, title, description, OG title
src/content/*.html|js    page bodies and page scripts, ported from design/screens
src/styles/              design CSS (tokens, base, components, motion, marketing, app) + site.css (site-only additions)
src/styles/pages/*.css   each design screen's own <style> block, inlined on that page only
src/layouts/Base.astro   head, nav, footer, theme, sprite
src/scripts/             hs.js (design behaviours) · hero.js · motion.ts
src/pages/               [...slug].astro renders pages.ts; 404; generated robots, sitemap, llms.txt,
                         agents.md, ai.txt, humans.txt, security.txt, manifest, favicon, icons/*.png, og/*.png
scripts/check-links.mjs  the dist link check
```

## Host notes
The site is served at the host root of scarcheck.tech, so `robots.txt`, `security.txt` and `/.well-known/` work there. Security headers (HSTS, CSP, nosniff, framing, referrer, permissions) come from `public/_headers`, which Cloudflare Pages reads. The CSP keeps `'unsafe-inline'` for scripts because the pages carry small inline scripts; hashes would break on every edit.

## Deliberate differences from the review / design
- Motion durations are tokens in `src/styles/tokens.css` here; `design/assets/css` still has the literal values.
- Design deviations are listed in `art/ART.md` → "Changes from the design".
