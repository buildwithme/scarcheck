import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { brokenLinks } from '../check-links.mjs';

test('brokenLinks: needs the base, resolves directories and files, ignores external links', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'links-'));
  try {
    fs.mkdirSync(path.join(dir, 'docs'));
    fs.writeFileSync(path.join(dir, 'docs', 'index.html'), '<a href="../">up</a>');
    fs.writeFileSync(path.join(dir, 'logo.svg'), '<svg/>');
    fs.writeFileSync(path.join(dir, 'index.html'), [
      '<a href="/b/docs/#x">ok</a><img src="/b/logo.svg"><a href="https://x.test/">ext</a><a href="#top">frag</a>',
      '<style>@font-face{src:url(/b/logo.svg)}</style>',
      '<a href="/docs/">no base</a><a href="/b/gone/">gone</a><link href="/b/missing.png">',
      '<source srcset="/b/logo.svg 1x, /still.png 2x">',
    ].join(''));
    assert.deepEqual(brokenLinks(dir, '/b'), ['index.html: /docs/ (missing base /b)', 'index.html: /b/gone/', 'index.html: /b/missing.png', 'index.html: /still.png (missing base /b)']);
  } finally { fs.rmSync(dir, { recursive: true, force: true }); }
});
