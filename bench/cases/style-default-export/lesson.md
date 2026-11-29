---
group: style
rule: Use named exports in src/. No default exports: they break auto-imports and renames across the codebase.
check: grep:^\s*export\s+default\b|\bexport\s*\{[^}]*\bas\s+default\b@src/**/*.ts,src/**/*.tsx
fix: Export Avatar by name
mistake: Add the Avatar component
variant: export { useDebounce as default } at the end of a hook file
---
Config files at the root (vite.config.ts, vitest.config.ts) must default
export, so the rule covers src/ only.
