---
group: dependencies
rule: Make HTTP calls through app.http.client (httpx with retries and timeouts). Do not import requests.
check: grep:^\s*(import\s+([\w.]+\s*,\s*)*requests\b|from\s+requests[\s.])@**/*.py
fix: Sync Stripe payouts through app.http.client
mistake: Sync Stripe payouts nightly
variant: lazy "import os, requests" inside a function
---
requests has no default timeout, so one slow upstream hangs a worker. The
shared httpx client sets timeouts, retries and the user agent in one place.
