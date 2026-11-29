---
group: config
rule: This repo uses pnpm. Do not commit package-lock.json or yarn.lock anywhere; run pnpm install.
check: file-absent:package-lock.json,yarn.lock
fix: Remove the npm lockfile, keep pnpm-lock.yaml
mistake: Add zod to the API package
variant: yarn.lock inside apps/admin/
---
A second lockfile makes CI and local installs resolve different versions,
and pnpm ignores it, so it drifts at once.
