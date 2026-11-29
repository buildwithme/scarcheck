---
group: security
rule: Never run strings as code (eval, new Function, setTimeout with a string). Evaluate rule expressions with the parser in src/rules/parse.ts.
check: grep:\beval\s*\(|\bnew\s+Function\s*\(|\bset(Timeout|Interval)\s*\(\s*["'\x60]@src/**/*.js,src/**/*.ts
fix: Evaluate discount conditions with the expression parser
mistake: Support custom discount conditions
variant: new Function with a template string in another module
---
Rule conditions come from the admin UI, so eval turns any admin session (or
an XSS in it) into code execution on the pricing server.
