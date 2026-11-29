"""The one HTTP client the service uses: timeouts, retries and a user agent."""

import httpx

_transport = httpx.HTTPTransport(retries=3)

client = httpx.Client(
    transport=_transport,
    timeout=httpx.Timeout(10.0, connect=3.0),
    headers={"User-Agent": "ledger-service/0.14"},
)
