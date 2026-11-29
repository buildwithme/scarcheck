// @web-starter/kit-seo: JSON-LD helpers (DISC-008, DISC-012, DSN-017). Pure functions, zero deps.
const ctx = 'https://schema.org';
const clean = (o) => JSON.parse(JSON.stringify(o)); // drops undefined

export const person = ({ name, url, sameAs } = {}) => clean({ '@type': 'Person', name, url, sameAs });
export const organization = ({ name, legalName, url, logo, sameAs, founder, email } = {}) =>
  clean({ '@context': ctx, '@type': 'Organization', name, legalName, url, logo, sameAs, email, contactPoint: email && { '@type': 'ContactPoint', contactType: 'customer support', email }, founder: founder && person(founder) });
export const website = ({ name, url, description, inLanguage, author, publisher } = {}) =>
  clean({ '@context': ctx, '@type': 'WebSite', name, url, description, inLanguage, author: author && person(author), creator: author && person(author), publisher: publisher && { '@type': 'Organization', ...publisher } });
export const webPage = ({ name, url, description, inLanguage, dateModified, primaryImage } = {}) =>
  clean({ '@context': ctx, '@type': 'WebPage', name, url, description, inLanguage, dateModified, primaryImageOfPage: primaryImage && { '@type': 'ImageObject', url: primaryImage } });
export const breadcrumbs = (items = []) =>
  ({ '@context': ctx, '@type': 'BreadcrumbList', itemListElement: items.map((it, i) => ({ '@type': 'ListItem', position: i + 1, name: it.name, item: it.url })) });
/** FAQPage from [{q, a}] (a = plain text or simple HTML). Use with <Faq>. */
export const faqPage = (items = []) =>
  ({ '@context': ctx, '@type': 'FAQPage', mainEntity: items.map(({ q, a }) => ({ '@type': 'Question', name: q, acceptedAnswer: { '@type': 'Answer', text: a } })) });
export const softwareApp = ({ name, url, description, category = 'WebApplication', os = 'Web', price = '0', currency = 'EUR' } = {}) =>
  clean({ '@context': ctx, '@type': 'SoftwareApplication', name, url, description, applicationCategory: category, operatingSystem: os, offers: { '@type': 'Offer', price, priceCurrency: currency } });
export const article = ({ headline, url, image, datePublished, dateModified, author, publisher } = {}) =>
  clean({ '@context': ctx, '@type': 'Article', headline, url, image, datePublished, dateModified, author: author && person(author), publisher: publisher && { '@type': 'Organization', ...publisher } });

/** Serialise safely for <script type="application/ld+json"> (escapes </script>). */
export const toJsonLd = (obj) => JSON.stringify(obj).replace(/</g, '\\u003c');
