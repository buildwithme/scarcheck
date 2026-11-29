---
group: dependencies
rule: Use date-fns for dates. Do not add moment: it is in maintenance mode and adds 70 KB to the bundle.
check: grep:(from\s*|require\(\s*|import\(\s*)["']moment(/[^"']*)?["']|"moment"\s*:@**/*.ts,**/*.tsx,**/*.js,**/*.mjs,package.json
fix: Replace moment with date-fns in the weekly report
mistake: Add the weekly invoice report
variant: require( "moment" ) with spaces, in a .js script outside src/
---
The app standardised on date-fns. moment is mutable, not tree-shakable and
in maintenance mode. Parse API dates with parseISO and format with format().
