# Scarline website

Public marketing site and docs for Scarline (lessons for AI coding agents). Plain static files built with Astro from the approved design in [`../design/`](../design/README.md), hosted on GitHub Pages as a project site: https://buildwithme.github.io/scarline/. No analytics, no forms, no accounts, no server code.

The public credit is one value, `author` in `site.config.mjs` (DSN-017); it feeds the footer, humans.txt, JSON-LD and the author meta. Set it to `null` to drop it everywhere. Every GitHub link derives from `repoUrl` in the same file.

## Run it
```bash
npm ci
npm run dev           # http://localhost:4321/scarline/
npm run build         # static site in dist/
npm run preview       # serve dist/ at http://localhost:4321/scarline/
npm test              # node:test: kit-seo, motion core, the link checker
npm run check:links   # after a build: every internal link in dist/ resolves under the base path
```

Screenshots: add `?shot=1` (final states, no animation) and `?theme=dark|light`.

## Deploy
Run `npm test` and `npm run check:links` here before you push: the workflow runs no tests.

`../.github/workflows/pages.yml` runs `npm ci` and `npm run build`, then publishes `dist/` with `actions/upload-pages-artifact` and `actions/deploy-pages` on every push to `main` (and on demand). In the repository settings, Pages > Source must be "GitHub Actions".

The site lives under a path, so `site` and `base` in `site.config.mjs` (and `astro.config.mjs`, which reads them) must match the Pages URL. Content HTML uses root-relative links like `/docs/`; `fill()` in `src/lib/site.ts` puts the base in front, and Astro code uses `url()` from the same file.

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

## Limits of a project site
GitHub Pages sets no custom headers (no CSP, HSTS or cache rules), and `robots.txt`, `security.txt` and `/.well-known/` are only honoured at the host root, which this project path does not own. They are still generated so a custom domain picks them up unchanged.

## Deliberate differences from the review / design
- Motion durations are tokens in `src/styles/tokens.css` here; `design/assets/css` still has the literal values.
- Design deviations are listed in `art/ART.md` → "Changes from the design".
