---
group: tests
rule: Do not skip a failing test to get CI green (it.skip, describe.skip, xit, xdescribe). Fix it, or delete it and say why in the commit.
check: grep:\b(it|test|describe)\.skip\s*\(|\bx(it|test|describe)\s*\(@**/*.test.ts,**/*.test.js,**/*.spec.ts,**/*.spec.js
fix: Fix the VAT line test instead of skipping it
mistake: Make the mailer tests pass
variant: xdescribe in another test file
---
A skipped test reads as covered in review and is never turned back on. The
receipt VAT test was skipped for 5 months before a wrong-VAT incident.
