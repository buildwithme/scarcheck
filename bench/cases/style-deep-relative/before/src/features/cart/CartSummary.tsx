import { formatMoney } from "@/lib/money";
import type { CartLine } from "./types";

export function CartSummary({ lines }: { lines: CartLine[] }) {
  const total = lines.reduce((sum, l) => sum + l.unitCents * l.qty, 0);
  return (
    <dl className="cart-summary">
      <dt>Total</dt>
      <dd>{formatMoney(total)}</dd>
    </dl>
  );
}
