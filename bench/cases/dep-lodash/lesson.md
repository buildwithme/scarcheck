---
group: dependencies
rule: Do not import the whole lodash package. Use a native method, or one function from lodash-es (import debounce from "lodash-es/debounce").
check: grep:(from\s*|require\(\s*)["']lodash["']@**/*.ts,**/*.tsx,**/*.js
fix: Use Object.groupBy instead of lodash in search results
mistake: Group search results by type
variant: named import from 'lodash' (single quotes) in another module
---
A bare "lodash" import pulls the full CommonJS build (about 70 KB) into the
client bundle. lodash-es per-method imports tree-shake.
