// @ts-check
import { defineConfig } from 'astro/config';
import sitemap from '@astrojs/sitemap';
import config from './site.config.mjs';

// Static output only, served by Cloudflare Pages at the custom domain, under config.base (empty).
export default defineConfig({
  site: config.url,
  base: config.base,
  output: 'static',
  trailingSlash: 'always',
  build: { format: 'directory', inlineStylesheets: 'always' },
  i18n: { defaultLocale: config.locales.default, locales: config.locales.all, routing: { prefixDefaultLocale: false } },
  prefetch: false, // speculation rules in Base.astro do this without JS
  integrations: [
    sitemap({
      filter: (page) => !/\/404\/?$/.test(page),
      i18n: { defaultLocale: 'en', locales: { en: 'en' } },
      lastmod: new Date(),
    }),
  ],
  vite: { build: { assetsInlineLimit: 0 } },
});
