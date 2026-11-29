---
group: apis
rule: Buffer() and new Buffer() are deprecated and unsafe (DEP0005). Use Buffer.from, Buffer.alloc or Buffer.allocUnsafe.
check: grep:(^|[^.\w$])Buffer\s*\(@**/*.js,**/*.mjs,**/*.cjs,**/*.ts
fix: Decode basic auth with Buffer.from
mistake: Accept basic auth on the admin API
variant: Buffer(n) without new, in a .mjs file
---
new Buffer(n) can return uninitialised memory, and Node prints a deprecation
warning on every call outside node_modules.
