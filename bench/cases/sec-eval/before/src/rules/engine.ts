import { compile, type Context } from "./parse";

export interface DiscountRule {
  id: string;
  condition: string; // e.g. "items >= 3 and total > 50"
  percent: number;
}

export function bestDiscount(rules: DiscountRule[], ctx: Context): number {
  let best = 0;
  for (const rule of rules) {
    if (compile(rule.condition)(ctx)) best = Math.max(best, rule.percent);
  }
  return best;
}
