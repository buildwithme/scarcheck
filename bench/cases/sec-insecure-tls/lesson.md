---
group: security
rule: Never turn off TLS certificate checks. For the internal CA, add it to RootCAs with internal/tlsconf.
check: grep:\bInsecureSkipVerify\s*(:|=)\s*true\b@**/*.go
fix: Trust the internal CA instead of skipping verification
mistake: Call the billing service from the gateway
variant: field assignment cfg.InsecureSkipVerify = true in another package
---
InsecureSkipVerify accepts any certificate, so anyone on the path can read
and change the traffic. Staging uses the internal CA; tlsconf loads it.
