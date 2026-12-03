// Every page: URL, content file (src/content/<file>.html + optional .js), meta, nav highlight.
// One list feeds the routes, the OG images, llms.txt and the sitemap.
export interface Page {
  path: string; file: string; title: string; description: string; og: string;
  current?: string; kind?: 'site'; type?: 'website' | 'article'; noindex?: boolean;
}
export const pages: Page[] = [
  { path: '/', file: 'index', og: 'home', title: 'Scarcheck', description: "Scarcheck turns a correction into a verified lesson, writes it into every agent's rules file and adds a check that catches the repeat. Local-first." },
  { path: '/how-it-works/', file: 'how-it-works', og: 'how-it-works', current: '/how-it-works/', title: 'How it works', description: 'The life of a lesson: correct once, prove it with evidence, compile it into five rules files, catch the repeat, age it out, share it with provenance.' },
  { path: '/docs/', file: 'docs', og: 'docs', current: '/docs/', title: 'Docs', description: 'Scarcheck documentation: install the CLI, write verified lessons, and run checks in agent hooks, pre-commit and CI. Open source, v0.1.' },
  { path: '/docs/quickstart/', file: 'docs-quickstart', og: 'quickstart', current: '/docs/', title: 'Quickstart', description: 'Install the Scarcheck CLI, set up a repo, learn your first verified lesson, and run its check in pre-commit, CI and agent hooks for Claude Code and Codex.' },
  { path: '/docs/lessons/', file: 'docs-lessons', og: 'lessons', current: '/docs/', title: 'Lesson file format', description: 'Reference for Scarcheck lesson files: front matter, check kinds, verification, lesson states, compile targets, the fenced block, token budget and expiry.' },
  { path: '/changelog/', file: 'changelog', og: 'changelog', current: '/changelog/', title: 'Changelog', description: 'What changed in Scarcheck, newest first. Releases of the CLI start with v0.1.0.' },
  { path: '/blog/', file: 'blog', og: 'blog', current: '/blog/', title: 'Blog', description: 'Essays and research from the people building Scarcheck: verified lessons for AI coding agents.' },
  { path: '/blog/lessons-not-memories/', file: 'blog-post', og: 'lessons-not-memories', current: '/blog/', type: 'article', title: 'Lessons, not memories', description: 'Coding agents do not need to remember more. They need to stop repeating the mistakes you already corrected. Why rules files and memory fall short.' },
  { path: '/about/', file: 'about', og: 'about', title: 'About', description: 'Why Scarcheck exists, the principles we build by, and what we will not do with your code or your lessons. Open source, Apache 2.0.' },
  { path: '/privacy/', file: 'privacy', og: 'privacy', title: 'Privacy', description: 'This site collects nothing: no analytics, no cookies, no forms. The Scarcheck CLI keeps transcripts and code on your machine.' },
];
export const ogTitles: Record<string, [string, string]> = Object.fromEntries([
  ...pages.map((p) => [p.og, [p.path === '/' ? 'Your agent made that mistake once.' : p.title, p.path === '/' ? 'Make it the last time.' : 'Scarcheck']]),
  ['default', ['Lessons, not memories.', 'Scarcheck']],
]);
const raw = import.meta.glob('../content/*.{html,js}', { query: '?raw', import: 'default', eager: true }) as Record<string, string>;
// Page-only CSS, lifted verbatim from each design screen's <style> block, inlined in that page's <head>.
const css = import.meta.glob('../styles/pages/*.css', { query: '?raw', import: 'default', eager: true }) as Record<string, string>;
export const content = (file: string) => ({ html: raw[`../content/${file}.html`], script: raw[`../content/${file}.js`], css: css[`../styles/pages/${file}.css`] });
