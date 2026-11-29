---
group: style
rule: Do not silence the type checker with @ts-ignore. Fix the type, or use @ts-expect-error with a reason.
check: grep:\x40ts-ignore\b@**/*.ts,**/*.tsx
fix: Type the region field instead of ignoring the error
mistake: Pass the region to the SDK
variant: //@ts-ignore with no space, in a .tsx file
---
@ts-ignore keeps hiding errors after the cause is gone. @ts-expect-error
fails once the error disappears, so stale suppressions get cleaned up.
