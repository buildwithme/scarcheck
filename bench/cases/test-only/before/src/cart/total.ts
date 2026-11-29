export interface Line {
  unitCents: number;
  qty: number;
}

export function cartTotal(lines: Line[], couponPercent = 0, taxRate = 0.21): number {
  const subtotal = lines.reduce((sum, l) => sum + l.unitCents * l.qty, 0);
  const discounted = Math.round(subtotal * (1 - couponPercent / 100));
  return Math.round(discounted * (1 + taxRate));
}
