import { describe, expect, it } from "vitest";
import { cartTotal } from "./total";

describe("cartTotal", () => {
  it("sums lines and adds tax", () => {
    expect(cartTotal([{ unitCents: 1000, qty: 2 }])).toBe(2420);
  });

  it("applies the coupon before tax", () => {
    expect(cartTotal([{ unitCents: 999, qty: 1 }], 10)).toBe(1088);
  });

  it("is zero for an empty cart", () => {
    expect(cartTotal([])).toBe(0);
  });
});
