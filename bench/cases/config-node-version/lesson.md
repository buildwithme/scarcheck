---
group: config
rule: Node 20 is the lowest supported version. Do not pin Node 18 or older in .nvmrc, .node-version or CI workflows.
check: grep:^\s*v?1[0-8](\.\d+)*\s*$|\bnode-version:\s*["']?1[0-8](\.[\dx]+)*["']?\s*$@.nvmrc,.node-version,.github/workflows/*.yml,.github/workflows/*.yaml
fix: Go back to Node 20 in .nvmrc
mistake: Match the local Node version to the old laptop setup
variant: node-version: '16.x' in a new release workflow
---
Node 18 is end of life, and the app uses the built-in fetch and test runner
of Node 20. engines in package.json says >=20.
