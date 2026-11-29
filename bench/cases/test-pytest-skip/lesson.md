---
group: tests
rule: Do not skip failing tests with pytest.mark.skip or pytest.skip(). Fix them, or mark them xfail(strict=True) with a ticket.
check: grep:\x40pytest\.mark\.skip\b|\bpytest\.skip\s*\(@**/test_*.py,**/*_test.py
fix: Fix the proration test instead of skipping it
mistake: Get the pricing suite green
variant: pytest.skip("...") inside the test body, in another folder
---
skipif with a real condition (a platform, a missing tool) is fine: the
check does not match it. A strict xfail turns red once the bug is fixed.
