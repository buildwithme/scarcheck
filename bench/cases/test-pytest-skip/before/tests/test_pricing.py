from decimal import Decimal

import pytest

from app.pricing import prorate


def test_full_month_is_full_price():
    assert prorate(Decimal("30.00"), 30, 30) == Decimal("30.00")


def test_prorate_rounds_half_up():
    assert prorate(Decimal("10.00"), 1, 3) == Decimal("3.33")


@pytest.mark.parametrize("days", [0, 1, 15])
def test_prorate_never_exceeds_monthly(days):
    assert prorate(Decimal("49.00"), days, 30) <= Decimal("49.00")
