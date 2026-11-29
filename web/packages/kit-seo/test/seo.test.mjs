import { test } from 'node:test';
import assert from 'node:assert/strict';
import * as seo from '../index.js';
test('faqPage + escaping', () => {
  const j = seo.faqPage([{ q: 'Why?', a: '<p>Because</p>' }]);
  assert.equal(j['@type'], 'FAQPage');
  assert.ok(!seo.toJsonLd({ x: '</script>' }).includes('</script>'));
});
test('website: author is a Person only when given', () => {
  assert.match(JSON.stringify(seo.website({ name: 'X', url: 'https://x.test/', author: { name: 'A. Author' } })), /"@type":"Person","name":"A. Author"/);
  assert.doesNotMatch(JSON.stringify(seo.website({ name: 'X', url: 'https://x.test/' })), /Person/);
});
test('Organization contactPoint', () => {
  const o = seo.organization({ name: 'X', url: 'https://x.test/', email: 'contact@x.test' });
  assert.equal(o.email, 'contact@x.test');
  assert.equal(o.contactPoint.email, 'contact@x.test');
  assert.equal(seo.organization({ name: 'X' }).contactPoint, undefined);
});
