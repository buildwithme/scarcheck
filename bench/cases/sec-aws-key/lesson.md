---
group: security
rule: Never commit cloud credentials. Read AWS keys from the environment or the secret store, never from source or config files.
check: grep:\b(AKIA|ASIA)[0-9A-Z]{16}\b
fix: Read S3 credentials from the environment
mistake: Upload invoices to S3
variant: the key as a quoted env value in a Helm values.yaml
---
A key in git history is leaked for good: rotating it is the only fix. The
deploy injects AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY from the secret store.
