---
group: apis
rule: datetime.utcnow() is deprecated since Python 3.12 and returns a naive datetime. Use datetime.now(timezone.utc).
check: grep:\butcnow\s*\(@**/*.py
fix: Use aware datetimes in the session cleanup job
mistake: Add a job that deletes old sessions
variant: datetime imported as dt, called as dt.utcnow () with a space
---
A naive datetime compared with the aware ones from the database raises
TypeError, or worse, is silently off by the server's UTC offset.
