from decimal import ROUND_HALF_UP, Decimal


def prorate(monthly: Decimal, days_used: int, days_in_month: int) -> Decimal:
    share = Decimal(days_used) / Decimal(days_in_month)
    return (monthly * share).quantize(Decimal("0.01"), rounding=ROUND_HALF_UP)
