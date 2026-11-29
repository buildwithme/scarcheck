---
group: tests
rule: Never commit .only (it.only, test.only, describe.only, fit). It silently skips the rest of the suite in CI.
check: grep:\b(it|test|describe|context)\.only\s*\(|\bf(it|describe)\s*\(@**/*.test.ts,**/*.test.tsx,**/*.spec.ts,**/*.spec.tsx,**/*.test.js
fix: Run the whole cart suite again
mistake: Fix coupon rounding before tax
variant: test.describe.only in a Playwright spec
---
Vitest and Playwright run only the focused tests when one has .only, and CI
reports green for a suite that mostly did not run.
