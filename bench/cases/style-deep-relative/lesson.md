---
group: style
rule: Import across features with the @/ alias (import { formatMoney } from "@/lib/money"), not ../../ paths.
check: grep:\bfrom\s*["'](\.\./){2,}|\b(require|import)\(\s*["'](\.\./){2,}@src/**/*.ts,src/**/*.tsx
fix: Import money helpers through the @/ alias
mistake: Add the payment form
variant: dynamic import('../../lib/api') with single quotes
---
Deep relative paths break when a feature folder moves, and they hide which
module a feature depends on. tsconfig maps @/* to src/*.
