---
group: style
rule: Server code logs through src/server/log.ts (pino), not console.log, console.info or console.debug.
check: grep:\bconsole\.(log|debug|info)\s*\(@src/server/**/*.ts
fix: Log order creation through the pino logger
mistake: Log when an order is created
variant: console.debug ( ... ) with spaces, in a background job
---
console output skips the JSON format, the request id and the redaction of
card fields, so it cannot be searched in the log store and can leak data.
