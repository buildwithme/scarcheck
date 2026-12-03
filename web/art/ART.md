# Art direction: Scarcheck

The approved art direction is the design system in [`../../design/`](../../design/README.md). This file is the short brief WSL DSN-001 asks for; the design system wins where they differ.

## One-line concept
**The lamp you carry back from a mistake.** Warm paper and near-black ink carry the interface; amber marks the one thing to do next, the brand, and the light in the hero.

## Audience
Developers and small teams who use AI coding agents (Claude Code, Codex, Cursor, Cline, Copilot) every day.

## Mood
Precise, warm, quiet. Engineer's notebook, not a SaaS brochure. No mascots, no emoji, no gradients for their own sake.

## Palette
Tokens: `src/styles/tokens.css` (from `design/system/design-system.md` §4, with every text pair contrast-checked there).
- Brand amber 400 `#FFB224` (fills, logo tile). Accent text: amber 700 `#9A5B00` on light, amber 300 `#FFC44D` on dark.
- Paper `#FBFAF6` page in light; ink 950 `#0C0B09` page and ink 900 `#13120F` surfaces in dark.

## Type pairing (3 families, 99 KB woff2 total, latin subsets in `public/fonts/`)
- Text and UI: **Geist** variable. Wordmark: lowercase `scarcheck`, Geist 600.
- Code and terminal: **Geist Mono** variable. The product is a CLI, so code is a first-class surface.
- Display accent: **Instrument Serif**, italic, one line per heading ("Make it the last time."). Approved in the design brief; it is the brand's voice.

## Motion language (`design/motion/motion.md`)
1. Hero: "One mistake, last time": the terminal replays a blocked repeat, the lesson fans out into five rules files.
2. Cross-document View Transitions between pages and on theme switch.
3. Scroll reveals, a pointer spotlight on cards, and a 2 px scroll-progress bar. All off under `prefers-reduced-motion`.

## References
- https://linear.app/changelog (restraint)
- https://vercel.com/docs (code-first docs)
- https://press.stripe.com (serif voice)
- https://www.raycast.com (terminal craft)

## Must NOT look like
A purple-gradient AI landing page, a centered three-icon feature grid, a chat-bubble "memory" product, or a generic shadcn kit.

## Changes from the design (review N18)
Recorded so the next diff against `design/` stays clean. All are deliberate.
- Home: a new FAQ section, and an "Example" badge on illustrative terminal output.
- Scroll-progress bar and the pointer spotlight on cards (motion language 3).
- GitHub stars removed; GitHub links point at the repository in `site.config.mjs` (`repoUrl`).
- Blog: the grid and the category filter removed (one post so far).
- Changelog rewritten to describe real pre-release work.
- Above-the-fold headers render without the reveal animation; the hero demo pauses off-screen.
- "Start free" became "Get it on GitHub", install commands are marked "At first release", and unbuilt features carry a "Planned" badge.
- Open source, no paid plans: the pricing, sign-up, sign-in, onboarding, dashboard and terms screens are not built, and privacy is one short page.
- Icon sprite trimmed to the icons in use.
