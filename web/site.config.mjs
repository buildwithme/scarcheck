// ─────────────────────────────────────────────────────────────────────────────
// site.config.mjs: Scarline marketing site config. Meta, JSON-LD, manifest, robots, llms.txt,
// ai.txt, agents.md, security.txt, OG images and icons are generated from it.
// Page list, titles and descriptions: src/lib/pages.ts.
// ─────────────────────────────────────────────────────────────────────────────

// GitHub Pages project site: every page lives under `base` on `url`.
const SITE = 'https://buildwithme.github.io';

export default {
  name: 'Scarline',
  shortName: 'Scarline',
  url: SITE,
  base: '/scarline',
  tagline: 'Lessons, not memories, for AI coding agents.',
  description:
    "Scarline turns a correction into a verified lesson, writes it into every agent's rules file and adds a check. Transcripts and your repository's files stay on your machine.",
  locales: { default: 'en', all: ['en'] },
  // Public credit (footer, humans.txt, JSON-LD author, meta author). Set to null to drop it everywhere.
  author: null,
  organization: { name: 'buildwithme', url: 'https://github.com/buildwithme' },
  // The source repository. Every GitHub link on the site derives from this one value.
  repoUrl: 'https://github.com/buildwithme/scarline',
  ai: { policy: 'allow' },
};
