# CLAUDE.md - Scarcheck website (`web/`)

This is the Scarcheck marketing site and docs (`web/` in optimumtechfusion/scarcheck), static files on Cloudflare Pages (company account, project `scarcheck`) at scarcheck.tech. File map and commands: [README.md](README.md). Design source: [`../design/`](../design/README.md); deviations go in [`art/ART.md`](art/ART.md).

## Rules
- Node >= 22.12 (`package.json` engines).
- Static Astro output only. No server code, forms, analytics or third-party scripts: the privacy page says the site collects nothing, keep that true.
- Only claim what the CLI does today. The list lives in one place, the `prerelease` alert in `src/lib/site.ts`; mark anything else with `{{planned}}`. Every link and button must do what it says.
- Scarcheck is free and open source (Apache 2.0). No prices, plans, sign-up or waitlist copy.
- Credit and repository: `author` and `repoUrl` in `site.config.mjs` are the only sources. Do not hard-code names or GitHub URLs (use `{{repo}}` in content HTML).
- Every internal link carries the base path: root-relative links in `src/content/*.html` get it from `fill()`, Astro code uses `url()` / `abs()` from `src/lib/site.ts`.
- Keep the reduced-motion branch in `src/styles/motion.css`.

## Editing pages
- Page list and metadata: `src/lib/pages.ts`. Bodies: `src/content/*.html`, filled by `fill()` in `src/lib/site.ts` (`{{repo}}`, `{{site_root}}`, `{{origin_enc}}`, `{{year}}`, `{{prerelease}}`, `{{planned}}`).
- One `<h1>` per page, everything inside `<main>`.
- Inline scripts are fine; no `onclick=` or `javascript:` URLs.
- Animate only transform/opacity, give every animation a reduced-motion answer, and use the `--dur-*` tokens.

## Done means
`npm test` green, `npm run build` clean and `npm run check:links` passes.
