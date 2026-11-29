from decimal import Decimal

from app.http import client

STRIPE_API = "https://api.stripe.com/v1"


def fetch_invoice(invoice_id: str, api_key: str) -> dict:
    resp = client.get(f"{STRIPE_API}/invoices/{invoice_id}", auth=(api_key, ""))
    resp.raise_for_status()
    return resp.json()


def amount_due(invoice: dict) -> Decimal:
    return Decimal(invoice["amount_due"]) / 100
