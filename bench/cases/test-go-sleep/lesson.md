---
group: tests
rule: No sleeps in tests (time.Sleep, a bare <-time.After). Advance the fake clock or wait on a channel.
check: grep:\btime\.Sleep\s*\(|^\s*<-\s*time\.After\s*\(@**/*_test.go
fix: Drive the retry test with the fake clock
mistake: Test the retry backoff
variant: a bare <-time.After(...) receive used as a sleep
---
Sleeps make the suite slow and flaky under load: the retry test failed one
CI run in 30. A select with a time.After timeout case is fine.
