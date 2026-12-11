// ─────────────────────────────────────────────────────────────────────────────
// site.config.mjs: Scarcheck marketing site config. Meta, JSON-LD, manifest, robots, llms.txt,
// ai.txt, agents.md, security.txt, OG images and icons are generated from it.
// Page list, titles and descriptions: src/lib/pages.ts.
// ─────────────────────────────────────────────────────────────────────────────

// Cloudflare Pages with the custom domain scarcheck.tech: pages live at the root (base '').
const SITE = 'https://scarcheck.tech';

export default {
  name: 'Scarcheck',
  shortName: 'Scarcheck',
  url: SITE,
  base: '',
  tagline: 'Lessons, not memories, for AI coding agents.',
  description:
    "Scarcheck turns a correction into a verified lesson, writes it into every agent's rules file and adds a check. Transcripts and your repository's files stay on your machine.",
  locales: { default: 'en', all: ['en'] },
  // Public credit (footer, humans.txt, JSON-LD author, meta author). Set to null to drop it everywhere.
  author: null,
  organization: { name: 'OPTIMUMTECH FUSION SRL', url: 'https://optimumtechfusion.com' },
  // The source repository. Every GitHub link on the site derives from this one value.
  repoUrl: 'https://github.com/optimumtechfusion/scarcheck',
  ai: { policy: 'allow' },
};
